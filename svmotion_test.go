package main

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/property"
	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"
)

// withVC runs f against a simulated vCenter with two clusters that both have a
// nested pool prod/web; four VMs of the first cluster are in its copy.
func withVC(t *testing.T, f func(ctx context.Context, c *vim25.Client, cs []Cluster)) {
	model := simulator.VPX()
	model.Cluster, model.Machine = 2, 6
	err := model.Run(func(ctx context.Context, c *vim25.Client) error {
		cs, err := listClusters(ctx, c)
		if err != nil {
			return err
		}
		if len(cs) != 2 {
			t.Fatalf("clusters = %+v", cs)
		}
		spec := types.DefaultResourceConfigSpec()
		var srcWeb ref
		for i, cl := range cs {
			prod, err := object.NewResourcePool(c, cl.Root).Create(ctx, "prod", spec)
			if err != nil {
				return err
			}
			web, err := prod.Create(ctx, "web", spec)
			if err != nil {
				return err
			}
			if i == 0 {
				srcWeb = web.Reference()
				if _, err := prod.Create(ctx, "only-in-source", spec); err != nil {
					return err
				}
			}
		}
		pools, err := walkPools(ctx, property.DefaultCollector(c), cs[0].Root)
		if err != nil {
			return err
		}
		if err := moveInto(ctx, c, srcWeb, pools[0].VMs[:4]); err != nil {
			return err
		}
		f(ctx, c, cs)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func moveInto(ctx context.Context, c *vim25.Client, pool ref, vms []ref) error {
	for _, r := range vms {
		task, err := object.NewVirtualMachine(c, r).Relocate(ctx,
			types.VirtualMachineRelocateSpec{Pool: &pool}, types.VirtualMachineMovePriorityDefaultPriority)
		if err != nil {
			return err
		}
		if err := task.Wait(ctx); err != nil {
			return err
		}
	}
	return nil
}

// driver runs commands and feeds their messages back until the predicate holds.
type driver struct {
	t    *testing.T
	m    *model
	msgs chan tea.Msg
}

func (d *driver) run(cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	go func() {
		msg := cmd()
		if b, ok := msg.(tea.BatchMsg); ok {
			for _, c := range b {
				d.run(c)
			}
			return
		}
		d.msgs <- msg
	}()
}

func (d *driver) until(what string, ok func() bool) {
	d.t.Helper()
	timeout := time.After(30 * time.Second)
	for !ok() {
		select {
		case msg := <-d.msgs:
			_, cmd := d.m.Update(msg)
			d.run(cmd)
		case <-timeout:
			d.t.Fatalf("timed out waiting for %s:\n%s", what, d.m.View())
		}
	}
}

func (d *driver) press(names ...string) {
	for _, s := range names {
		k := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)}
		switch s {
		case "enter":
			k = tea.KeyMsg{Type: tea.KeyEnter}
		case "esc":
			k = tea.KeyMsg{Type: tea.KeyEsc}
		case "down":
			k = tea.KeyMsg{Type: tea.KeyDown}
		}
		_, cmd := d.m.Update(k)
		d.run(cmd)
	}
}

func TestMigrateThroughTUI(t *testing.T) {
	withVC(t, func(ctx context.Context, c *vim25.Client, cs []Cluster) {
		m := newModel(ctx, c, 3)
		m.w, m.h = 120, 22
		d := &driver{t, m, make(chan tea.Msg, 100)}
		show := func() { t.Log("\n" + m.View()) }
		d.run(m.Init())
		d.until("clusters", func() bool { return m.screen == scrSource })
		show()
		d.press("enter", "enter")
		d.until("VMs", func() bool { return m.screen == scrVMs })
		if len(m.inv.VMs) != 6 {
			t.Fatalf("VMs = %d", len(m.inv.VMs))
		}
		d.press("a", " ") // all, then drop the first one
		show()
		left := m.inv.VMs[0].Ref
		d.press("enter")
		show()
		d.press("enter")
		show()
		want := map[ref]string{}
		for _, p := range m.plans {
			if p.Blocked != "" {
				t.Errorf("%s blocked: %s", p.VM.Name, p.Blocked)
			}
			want[p.VM.Ref] = p.VM.Pool.Path
		}
		if len(want) != 5 {
			t.Fatalf("planned %d", len(want))
		}
		d.press("y")
		d.until("finish", func() bool { return m.finished })
		show()
		if code := m.report(os.Stdout, "x.log"); code != 0 {
			t.Errorf("exit code %d", code)
		}

		path := map[ref]string{}
		pools, err := walkPools(ctx, property.DefaultCollector(c), cs[1].Root)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range pools {
			path[p.Ref] = p.Path
		}
		nested := 0
		for r, w := range want {
			var vm mo.VirtualMachine
			if err := property.DefaultCollector(c).RetrieveOne(ctx, r, []string{"resourcePool"}, &vm); err != nil {
				t.Fatal(err)
			}
			got, ok := path[*vm.ResourcePool]
			if !ok || got != w {
				t.Errorf("%s in pool %q (in destination: %v), want %q", r.Value, got, ok, w)
			}
			if w == "/prod/web" {
				nested++
			}
		}
		if nested == 0 {
			t.Error("no VM exercised the nested pool")
		}
		var vm mo.VirtualMachine
		_ = property.DefaultCollector(c).RetrieveOne(ctx, left, []string{"resourcePool"}, &vm)
		if _, moved := path[*vm.ResourcePool]; moved {
			t.Error("unselected VM was moved")
		}
	})
}

func TestStopSkipsQueued(t *testing.T) {
	withVC(t, func(ctx context.Context, c *vim25.Client, cs []Cluster) {
		inv, err := loadInventory(ctx, c, cs[0], cs[1])
		if err != nil {
			t.Fatal(err)
		}
		r := newRunner(c, buildPlans(inv.VMs, inv, nil))
		r.poll = 10 * time.Millisecond
		r.Stop()
		r.Start(ctx, 2)
		n := 0
		for e := range r.Events {
			if e.State != Skipped {
				t.Errorf("event %+v", e)
			}
			n++
		}
		if n != 6 {
			t.Errorf("events = %d", n)
		}
	})
}

func TestMovedVMFails(t *testing.T) {
	withVC(t, func(ctx context.Context, c *vim25.Client, cs []Cluster) {
		inv, err := loadInventory(ctx, c, cs[0], cs[1])
		if err != nil {
			t.Fatal(err)
		}
		plans := buildPlans(inv.VMs[:1], inv, nil)
		plans[0].VM.Pool.Ref.Value = "resgroup-other"
		r := newRunner(c, plans)
		r.Start(ctx, 1)
		var last Event
		for e := range r.Events {
			last = e
		}
		if last.State != Failed || !strings.Contains(last.Err.Error(), "changed resource pool") {
			t.Errorf("got %+v", last)
		}
	})
}

func TestMatchPool(t *testing.T) {
	dst := []Pool{{Path: ""}, {Path: "/a/x", Name: "x"}, {Path: "/b/x", Name: "x"}, {Path: "/c/y", Name: "y"}, {Path: "/v", Name: "v", VApp: true}}
	for _, tc := range []struct{ src, name, want, err string }{
		{"", "Resources", "", ""},
		{"/b/x", "x", "/b/x", ""},
		{"/y", "y", "/c/y", ""},
		{"/x", "x", "", "2 pools"},
		{"/z", "z", "", "no resource pool"},
		{"/v", "v", "", "no resource pool"},
	} {
		got, err := matchPool(Pool{Path: tc.src, Name: tc.name}, dst)
		if (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) || got.Path != tc.want {
			t.Errorf("%q: got %q, %v", tc.src, got.Path, err)
		}
	}
}

func TestPlanPlacementAndBlocks(t *testing.T) {
	r := func(s string) ref { return ref{Type: "X", Value: s} }
	set := func(s ...string) map[ref]bool {
		m := map[ref]bool{}
		for _, x := range s {
			m[r(x)] = true
		}
		return m
	}
	inv := &Inventory{Names: map[ref]string{r("d9"): "local"}, Target: Target{
		Pools: []Pool{{Path: ""}},
		Hosts: []Host{
			{Ref: r("h1"), Name: "h1", FreeMB: 100, Networks: set("n1"), Datastores: set("d1")},
			{Ref: r("h2"), Name: "h2", FreeMB: 80, Networks: set("n1"), Datastores: set("d1", "d2")},
		}}}
	vm := func(ds string) VM {
		return VM{Connected: true, Power: "poweredOn", MemMB: 50, Networks: []ref{r("n1")}, Datastores: []ref{r(ds)}}
	}
	p := buildPlans([]VM{vm("d1"), vm("d1"), vm("d2"), vm("d9")}, inv, nil)
	if p[0].Host.Name != "h1" || p[1].Host.Name != "h2" || p[2].Host.Name != "h2" {
		t.Errorf("placement: %v %v %v", p[0].Host, p[1].Host, p[2].Host)
	}
	if !strings.Contains(p[3].Blocked, `"local"`) {
		t.Errorf("blocked = %q", p[3].Blocked)
	}
	if p = buildPlans([]VM{vm("d9")}, inv, &Datastore{Ref: r("d2")}); p[0].Blocked != "" || p[0].Host.Name != "h2" {
		t.Errorf("storage move: %+v", p[0])
	}
	inv.Target.Cluster.DRS = true
	if p = buildPlans([]VM{vm("d1")}, inv, nil); p[0].Host != nil {
		t.Error("host should be left to DRS")
	}
}
