package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"time"

	"github.com/vmware/govmomi"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/property"
	"github.com/vmware/govmomi/session"
	"github.com/vmware/govmomi/session/keepalive"
	"github.com/vmware/govmomi/view"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"
)

type ref = types.ManagedObjectReference

type Cluster struct {
	Ref    ref
	Name   string
	DC     ref
	DCName string
	DRS    bool
	Root   ref // root resource pool
}

type Pool struct {
	Ref  ref
	Path string // relative to the cluster's root pool; "" is the root itself
	Name string
	VApp bool
	VMs  []ref
}

type VM struct {
	Ref        ref
	Name       string
	Power      types.VirtualMachinePowerState
	Connected  bool
	Pool       Pool
	Networks   []ref
	Datastores []ref
	MemMB      int64
	DiskBytes  int64 // space used on the datastores
	DiskSize   int64 // provisioned: used plus what thin disks can still grow to
}

type Host struct {
	Ref        ref
	Name       string
	FreeMB     int64
	Networks   map[ref]bool
	Datastores map[ref]bool
}

type Datastore struct {
	Ref  ref
	Name string
	Free int64
}

// Target is everything we need to know about the destination cluster.
type Target struct {
	Cluster    Cluster
	Pools      []Pool
	Hosts      []Host // only hosts that can receive VMs
	Datastores []Datastore
}

// Inventory is one source/destination pair as shown in the TUI.
type Inventory struct {
	Source Cluster
	VMs    []VM
	Target Target
	Names  map[ref]string // networks and datastores
}

func connect(ctx context.Context, u *url.URL, insecure bool, caFile string) (*govmomi.Client, error) {
	user := u.User
	u.User = nil
	sc := soap.NewClient(u, insecure)
	if caFile != "" {
		if err := sc.SetRootCAs(caFile); err != nil {
			return nil, err
		}
	}
	vc, err := vim25.NewClient(ctx, sc)
	if err != nil {
		return nil, err
	}
	// Keep the session alive while the user is reading a screen.
	vc.RoundTripper = keepalive.NewHandlerSOAP(vc.RoundTripper, 5*time.Minute, nil)
	c := &govmomi.Client{Client: vc, SessionManager: session.NewManager(vc)}
	if err := c.Login(ctx, user); err != nil {
		return nil, err
	}
	if !vc.IsVC() {
		_ = c.Logout(ctx)
		return nil, errors.New("this is an ESXi host, not a vCenter")
	}
	return c, nil
}

func inView(ctx context.Context, c *vim25.Client, root ref, kind string, props []string, dst any) error {
	v, err := view.NewManager(c).CreateContainerView(ctx, root, []string{kind}, true)
	if err != nil {
		return err
	}
	defer func() { _ = v.Destroy(context.WithoutCancel(ctx)) }()
	return v.Retrieve(ctx, []string{kind}, props, dst)
}

func listClusters(ctx context.Context, c *vim25.Client) ([]Cluster, error) {
	var dcs []mo.Datacenter
	if err := inView(ctx, c, c.ServiceContent.RootFolder, "Datacenter", []string{"name"}, &dcs); err != nil {
		return nil, err
	}
	var out []Cluster
	for _, dc := range dcs {
		var cs []mo.ClusterComputeResource
		if err := inView(ctx, c, dc.Self, "ClusterComputeResource",
			[]string{"name", "resourcePool", "configurationEx"}, &cs); err != nil {
			return nil, err
		}
		for _, cl := range cs {
			if cl.ResourcePool == nil {
				continue
			}
			x := Cluster{Ref: cl.Self, Name: cl.Name, DC: dc.Self, DCName: dc.Name, Root: *cl.ResourcePool}
			if cfg, ok := cl.ConfigurationEx.(*types.ClusterConfigInfoEx); ok && cfg.DrsConfig.Enabled != nil {
				x.DRS = *cfg.DrsConfig.Enabled
			}
			out = append(out, x)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].DCName != out[j].DCName {
			return out[i].DCName < out[j].DCName
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// walkPools returns the cluster's resource pools, root first, with their paths.
func walkPools(ctx context.Context, pc *property.Collector, root ref) ([]Pool, error) {
	var out []Pool
	parent := map[ref]string{}
	level := []ref{root}
	for len(level) > 0 {
		var rps, apps []ref
		for _, r := range level {
			if r.Type == "VirtualApp" {
				apps = append(apps, r)
			} else {
				rps = append(rps, r)
			}
		}
		var found []mo.ResourcePool
		props := []string{"name", "resourcePool", "vm"}
		if len(rps) > 0 {
			if err := pc.Retrieve(ctx, rps, props, &found); err != nil {
				return nil, err
			}
		}
		if len(apps) > 0 {
			var va []mo.VirtualApp
			if err := pc.Retrieve(ctx, apps, props, &va); err != nil {
				return nil, err
			}
			for _, a := range va {
				found = append(found, a.ResourcePool)
			}
		}
		level = nil
		for _, p := range found {
			path := ""
			if p.Self != root {
				path = parent[p.Self] + "/" + p.Name
			}
			out = append(out, Pool{Ref: p.Self, Path: path, Name: p.Name, VApp: p.Self.Type == "VirtualApp", VMs: p.Vm})
			for _, child := range p.ResourcePool {
				parent[child] = path
				level = append(level, child)
			}
		}
	}
	return out, nil
}

func loadInventory(ctx context.Context, c *vim25.Client, src, dst Cluster) (*Inventory, error) {
	pc := property.DefaultCollector(c)
	inv := &Inventory{Source: src, Target: Target{Cluster: dst}, Names: map[ref]string{}}

	pools, err := walkPools(ctx, pc, src.Root)
	if err != nil {
		return nil, fmt.Errorf("source resource pools: %w", err)
	}
	if inv.Target.Pools, err = walkPools(ctx, pc, dst.Root); err != nil {
		return nil, fmt.Errorf("destination resource pools: %w", err)
	}

	poolOf := map[ref]Pool{}
	var vmRefs []ref
	for _, p := range pools {
		for _, r := range p.VMs {
			vmRefs = append(vmRefs, r)
		}
		poolOf[p.Ref] = p
	}
	names := map[ref]bool{}
	if len(vmRefs) > 0 {
		var vms []mo.VirtualMachine
		if err := pc.Retrieve(ctx, vmRefs, []string{"name", "runtime.powerState", "runtime.connectionState",
			"resourcePool", "network", "datastore", "summary.config.memorySizeMB", "summary.storage"}, &vms); err != nil {
			return nil, fmt.Errorf("source VMs: %w", err)
		}
		for _, m := range vms {
			if m.ResourcePool == nil {
				continue
			}
			pool, ok := poolOf[*m.ResourcePool]
			if !ok {
				continue // left the source cluster while we were reading
			}
			v := VM{Ref: m.Self, Name: m.Name, Power: m.Runtime.PowerState,
				Connected: m.Runtime.ConnectionState == types.VirtualMachineConnectionStateConnected,
				Pool:      pool, Networks: m.Network, Datastores: m.Datastore,
				MemMB: int64(m.Summary.Config.MemorySizeMB)}
			if m.Summary.Storage != nil {
				v.DiskBytes = m.Summary.Storage.Committed
				v.DiskSize = m.Summary.Storage.Committed + m.Summary.Storage.Uncommitted
			}
			for _, r := range append(append([]ref{}, m.Network...), m.Datastore...) {
				names[r] = true
			}
			inv.VMs = append(inv.VMs, v)
		}
		sort.Slice(inv.VMs, func(i, j int) bool { return inv.VMs[i].Name < inv.VMs[j].Name })
	}

	var hosts []mo.HostSystem
	if err := inView(ctx, c, dst.Ref, "HostSystem", []string{"name", "runtime.connectionState",
		"runtime.inMaintenanceMode", "runtime.powerState", "network", "datastore",
		"summary.hardware", "summary.quickStats"}, &hosts); err != nil {
		return nil, fmt.Errorf("destination hosts: %w", err)
	}
	dsRefs := map[ref]bool{}
	for _, h := range hosts {
		if h.Runtime.ConnectionState != types.HostSystemConnectionStateConnected ||
			h.Runtime.PowerState != types.HostSystemPowerStatePoweredOn || h.Runtime.InMaintenanceMode {
			continue
		}
		x := Host{Ref: h.Self, Name: h.Name, Networks: map[ref]bool{}, Datastores: map[ref]bool{}}
		if h.Summary.Hardware != nil {
			x.FreeMB = h.Summary.Hardware.MemorySize>>20 - int64(h.Summary.QuickStats.OverallMemoryUsage)
		}
		for _, r := range h.Network {
			x.Networks[r] = true
		}
		for _, r := range h.Datastore {
			x.Datastores[r] = true
			dsRefs[r] = true
		}
		inv.Target.Hosts = append(inv.Target.Hosts, x)
	}
	if len(dsRefs) > 0 {
		var dss []mo.Datastore
		if err := pc.Retrieve(ctx, keys(dsRefs), []string{"summary"}, &dss); err != nil {
			return nil, fmt.Errorf("destination datastores: %w", err)
		}
		for _, d := range dss {
			mm := d.Summary.MaintenanceMode
			if d.Summary.Accessible && (mm == "" || mm == string(types.DatastoreSummaryMaintenanceModeStateNormal)) {
				inv.Target.Datastores = append(inv.Target.Datastores,
					Datastore{Ref: d.Self, Name: d.Summary.Name, Free: d.Summary.FreeSpace})
			}
		}
		sort.Slice(inv.Target.Datastores, func(i, j int) bool {
			return inv.Target.Datastores[i].Name < inv.Target.Datastores[j].Name
		})
	}
	if len(names) > 0 {
		var oc []types.ObjectContent
		if err := pc.Retrieve(ctx, keys(names), []string{"name"}, &oc); err != nil {
			return nil, fmt.Errorf("network and datastore names: %w", err)
		}
		for _, o := range oc {
			for _, p := range o.PropSet {
				if s, ok := p.Val.(string); ok {
					inv.Names[o.Obj] = s
				}
			}
		}
	}
	return inv, nil
}

func keys(m map[ref]bool) []ref {
	out := make([]ref, 0, len(m))
	for r := range m {
		out = append(out, r)
	}
	return out
}

// startRelocate submits the migration. sent reports whether vCenter may have
// received the request, so a lost connection isn't mistaken for a clean failure.
func startRelocate(ctx context.Context, c *vim25.Client, p Plan) (task *object.Task, sent bool, err error) {
	var cur mo.VirtualMachine
	if err := property.DefaultCollector(c).RetrieveOne(ctx, p.VM.Ref, []string{"resourcePool"}, &cur); err != nil {
		return nil, false, err
	}
	if cur.ResourcePool == nil || *cur.ResourcePool != p.VM.Pool.Ref {
		return nil, false, errors.New("VM changed resource pool since it was listed; reload and try again")
	}
	t, err := object.NewVirtualMachine(c, p.VM.Ref).Relocate(ctx, relocateSpec(p), types.VirtualMachineMovePriorityDefaultPriority)
	return t, err == nil || !soap.IsSoapFault(err), err
}

func relocateSpec(p Plan) types.VirtualMachineRelocateSpec {
	spec := types.VirtualMachineRelocateSpec{Pool: &p.Pool.Ref}
	if p.Host != nil {
		spec.Host = &p.Host.Ref
	}
	if p.Datastore != nil {
		spec.Datastore = &p.Datastore.Ref
	}
	return spec
}
