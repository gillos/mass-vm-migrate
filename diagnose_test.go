package main

import (
	"context"
	"strings"
	"testing"

	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/types"
)

func TestFailureDetails(t *testing.T) {
	withVC(t, func(ctx context.Context, c *vim25.Client, cs []Cluster) {
		inv, err := loadInventory(ctx, c, cs[0], cs[1])
		if err != nil {
			t.Fatal(err)
		}
		plans := buildPlans(inv.VMs[:1], inv, nil)

		// Any failing task exercises the path; the VM is already powered on.
		task, err := object.NewVirtualMachine(c, inv.VMs[0].Ref).PowerOn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		st, err := newRunner(c, plans).follow(ctx, 0, plans[0], task)
		if st != Failed || err == nil || !strings.Contains(err.Error(), "InvalidPowerState") || !strings.Contains(err.Error(), "check") {
			t.Errorf("%v: %v", st, err)
		}

		ds := inv.Target.Datastores[0]
		fault := types.StorageVmotionIncompatible{Datastore: &ds.Ref}
		fault.FaultCause = &types.LocalizedMethodFault{Fault: &types.InvalidDatastore{}, LocalizedMessage: "the cause"}
		lf := types.LocalizedMethodFault{Fault: &fault, LocalizedMessage: "not compatible"}
		got := describeFault(ctx, c, &lf)
		want := "not compatible [StorageVmotionIncompatible] (datastore " + ds.Name + "); the cause [InvalidDatastore]"
		if got != want {
			t.Errorf("got  %s\nwant %s", got, want)
		}
		sum := summarizeCheck(ctx, c, []types.CheckResult{
			{Warning: []types.LocalizedMethodFault{lf}}, {Warning: []types.LocalizedMethodFault{lf}}})
		if sum != "check warning: "+want+" (2 of 2 results)" {
			t.Error(sum)
		}
	})
}
