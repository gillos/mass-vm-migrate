package main

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/property"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/types"
)

// describeFault returns the fault's message, type, details, the datastore it
// names and its chain of causes. vCenter's top-level message often omits them.
func describeFault(ctx context.Context, c *vim25.Client, f *types.LocalizedMethodFault) string {
	var parts []string
	for depth := 0; f != nil && depth < 10; depth++ {
		msg := f.LocalizedMessage
		if f.Fault == nil {
			parts = append(parts, msg)
			break
		}
		kind := strings.TrimPrefix(fmt.Sprintf("%T", f.Fault), "*types.")
		if msg == "" {
			msg = kind
		} else {
			msg += " [" + kind + "]"
		}
		// Several storage faults carry the datastore as a reference.
		if v := reflect.Indirect(reflect.ValueOf(f.Fault)); v.Kind() == reflect.Struct {
			if d := v.FieldByName("Datastore"); d.IsValid() {
				if r, ok := d.Interface().(*ref); ok && r != nil {
					msg += " (datastore " + nameOf(ctx, c, *r) + ")"
				}
			}
		}
		parts = append(parts, msg)
		mf := f.Fault.GetMethodFault()
		if mf == nil {
			break
		}
		for _, m := range mf.FaultMessage {
			text := m.Message
			if text == "" {
				text = m.Key
				for _, a := range m.Arg {
					text += fmt.Sprintf(" %s=%v", a.Key, a.Value)
				}
			}
			if text != "" && !slices.Contains(parts, text) {
				parts = append(parts, text)
			}
		}
		f = mf.FaultCause
	}
	return strings.Join(parts, "; ")
}

func nameOf(ctx context.Context, c *vim25.Client, r ref) string {
	var oc []types.ObjectContent
	if err := property.DefaultCollector(c).Retrieve(ctx, []ref{r}, []string{"name"}, &oc); err == nil {
		for _, o := range oc {
			for _, p := range o.PropSet {
				if s, ok := p.Val.(string); ok {
					return s
				}
			}
		}
	}
	return r.Value
}

// placementError means DRS could not place the VM although vCenter's check found
// nothing wrong with the move, so naming a host may work.
type placementError struct{ error }

// explainFailure describes why a relocate task failed, and adds what vCenter's
// own check says about the same move. The check changes nothing.
func explainFailure(ctx context.Context, c *vim25.Client, p Plan, f *types.LocalizedMethodFault) error {
	ctx, done := context.WithTimeout(ctx, time.Minute)
	defer done()
	if f == nil {
		return errors.New("task failed without a reason")
	}
	text := describeFault(ctx, c, f)
	if _, ok := f.Fault.(*types.RequestCanceled); ok {
		return errors.New(text)
	}
	res, err := checkRelocate(ctx, c, p)
	if err != nil {
		return fmt.Errorf("%s | vCenter check could not run: %v", text, err)
	}
	err = errors.New(text + " | " + summarizeCheck(ctx, c, res))
	clean := len(res) > 0
	for _, r := range res {
		clean = clean && len(r.Error) == 0 && len(r.Warning) == 0
	}
	if _, ok := f.Fault.(*types.StorageVmotionIncompatible); ok && clean && p.Host == nil {
		return placementError{err}
	}
	return err
}

func checkRelocate(ctx context.Context, c *vim25.Client, p Plan) ([]types.CheckResult, error) {
	if c.ServiceContent.VmProvisioningChecker == nil {
		return nil, errors.New("not supported by this vCenter")
	}
	r, err := methods.CheckRelocate_Task(ctx, c, &types.CheckRelocate_Task{
		This: *c.ServiceContent.VmProvisioningChecker, Vm: p.VM.Ref, Spec: relocateSpec(p)})
	if err != nil {
		return nil, err
	}
	info, err := object.NewTask(c, r.Returnval).WaitForResult(ctx)
	if err != nil {
		return nil, err
	}
	a, ok := info.Result.(types.ArrayOfCheckResult)
	if !ok {
		return nil, errors.New("empty result")
	}
	return a.CheckResult, nil
}

// summarizeCheck groups the per-host results so each problem is listed once.
func summarizeCheck(ctx context.Context, c *vim25.Client, res []types.CheckResult) string {
	var order []string
	hosts := map[string]int{}
	add := func(kind string, faults []types.LocalizedMethodFault) {
		for i := range faults {
			s := kind + ": " + describeFault(ctx, c, &faults[i])
			if hosts[s] == 0 {
				order = append(order, s)
			}
			hosts[s]++
		}
	}
	for _, r := range res {
		add("check error", r.Error)
	}
	for _, r := range res {
		add("check warning", r.Warning)
	}
	if len(order) == 0 {
		return "vCenter check found no errors or warnings"
	}
	for i, s := range order {
		order[i] = fmt.Sprintf("%s (%d of %d results)", s, hosts[s], len(res))
	}
	return strings.Join(order, " | ")
}
