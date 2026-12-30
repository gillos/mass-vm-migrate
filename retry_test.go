package main

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/vmware/govmomi/property"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"
)

// brokenDRS fails relocations the way a vCenter does whose storage placement
// rejects the datastore: always without a host, and with one too if hostToo.
// checkFails makes the relocate check unavailable.
type brokenDRS struct {
	soap.RoundTripper
	hostToo, checkFails bool
	relocates           atomic.Int32
}

var fakeTask = ref{Type: "Task", Value: "task-placement-failed"}

func (b *brokenDRS) RoundTrip(ctx context.Context, req, res soap.HasFault) error {
	switch q := req.(type) {
	case *methods.RelocateVM_TaskBody:
		b.relocates.Add(1)
		if q.Req.Spec.Host == nil || b.hostToo {
			res.(*methods.RelocateVM_TaskBody).Res = &types.RelocateVM_TaskResponse{Returnval: fakeTask}
			return nil
		}
	case *methods.RetrievePropertiesExBody:
		if q.Req.SpecSet[0].ObjectSet[0].Obj == fakeTask {
			info := types.TaskInfo{Task: fakeTask, State: types.TaskInfoStateError,
				Error: &types.LocalizedMethodFault{Fault: &types.StorageVmotionIncompatible{},
					LocalizedMessage: "The datastore is not compatible with the virtual machine."}}
			res.(*methods.RetrievePropertiesExBody).Res = &types.RetrievePropertiesExResponse{
				Returnval: &types.RetrieveResult{Objects: []types.ObjectContent{{Obj: fakeTask,
					PropSet: []types.DynamicProperty{{Name: "info", Val: info}}}}}}
			return nil
		}
	case *methods.CheckRelocate_TaskBody:
		if b.checkFails {
			return context.DeadlineExceeded
		}
	}
	return b.RoundTripper.RoundTrip(ctx, req, res)
}

func TestRetryWithExplicitHost(t *testing.T) {
	for _, tc := range []struct {
		name                string
		hostToo, checkFails bool
		state               State
		relocates           int32
	}{
		{"host works", false, false, Done, 2},
		{"host fails too", true, false, Failed, 2},
		{"check not clean", false, true, Failed, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withVC(t, func(ctx context.Context, c *vim25.Client, cs []Cluster) {
				inv, err := loadInventory(ctx, c, cs[0], cs[1])
				if err != nil {
					t.Fatal(err)
				}
				plans := buildPlans(inv.VMs[:1], inv, nil)
				if plans[0].Host != nil || plans[0].Fallback == nil {
					t.Fatalf("plan = %+v", plans[0])
				}
				b := &brokenDRS{RoundTripper: c.RoundTripper, hostToo: tc.hostToo, checkFails: tc.checkFails}
				c.RoundTripper = b
				r := newRunner(c, plans)
				r.Start(ctx, 1)
				var last Event
				for e := range r.Events {
					last = e
				}
				if last.State != tc.state || b.relocates.Load() != tc.relocates {
					t.Fatalf("%v after %d relocates: %v", last.State, b.relocates.Load(), last.Err)
				}
				if tc.hostToo && !strings.Contains(last.Err.Error(), "then on host "+plans[0].Fallback.Name) {
					t.Error(last.Err)
				}
				if tc.state == Done {
					var vm mo.VirtualMachine
					if err := property.DefaultCollector(c).RetrieveOne(ctx, plans[0].VM.Ref, []string{"runtime.host", "resourcePool"}, &vm); err != nil {
						t.Fatal(err)
					}
					if *vm.Runtime.Host != plans[0].Fallback.Ref || *vm.ResourcePool != plans[0].Pool.Ref {
						t.Errorf("host %v pool %v", vm.Runtime.Host, vm.ResourcePool)
					}
				}
			})
		})
	}
}
