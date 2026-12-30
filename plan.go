package main

import (
	"fmt"
	"strings"
)

// Plan is the resolved move for one VM. Blocked is set when it must not be tried.
type Plan struct {
	VM        VM
	Pool      Pool
	Host      *Host      // nil: DRS places the VM
	Fallback  *Host      // tried if DRS can't place the VM
	Datastore *Datastore // nil: storage stays where it is
	Blocked   string
}

func (p Pool) String() string {
	if p.Path == "" {
		return "(cluster root)"
	}
	return strings.TrimPrefix(p.Path, "/")
}

// matchPool finds the pool with the same path, or else the only pool with the same name.
func matchPool(src Pool, dst []Pool) (Pool, error) {
	var byName []Pool
	for _, p := range dst {
		if p.VApp {
			continue
		}
		if p.Path == src.Path {
			return p, nil
		}
		if p.Path != "" && p.Name == src.Name {
			byName = append(byName, p)
		}
	}
	switch len(byName) {
	case 1:
		return byName[0], nil
	case 0:
		return Pool{}, fmt.Errorf("no resource pool %q in destination", src)
	}
	return Pool{}, fmt.Errorf("%d pools named %q in destination, none at the same path", len(byName), src.Name)
}

func buildPlans(vms []VM, inv *Inventory, ds *Datastore) []Plan {
	free := map[ref]int64{}
	for _, h := range inv.Target.Hosts {
		free[h.Ref] = h.FreeMB
	}
	out := make([]Plan, 0, len(vms))
	for _, vm := range vms {
		p := Plan{VM: vm, Datastore: ds}
		var err error
		switch {
		case !vm.Connected:
			p.Blocked = "VM is disconnected or inaccessible"
		case vm.Pool.VApp:
			p.Blocked = "VM is in vApp " + vm.Pool.Name
		case len(inv.Target.Hosts) == 0:
			p.Blocked = "no usable host in destination cluster"
		default:
			if p.Pool, err = matchPool(vm.Pool, inv.Target.Pools); err != nil {
				p.Blocked = err.Error()
			}
		}
		if p.Blocked == "" {
			best, why := pickHost(vm, inv, ds, free)
			if best == nil {
				p.Blocked = why
			} else {
				if inv.Target.Cluster.DRS {
					p.Fallback = best
				} else {
					p.Host = best
				}
				if vm.Power == "poweredOn" {
					free[best.Ref] -= vm.MemMB
				}
			}
		}
		out = append(out, p)
	}
	return out
}

// pickHost returns the host with most free memory that sees all the VM's
// networks and storage, or nil and the reason there is none.
func pickHost(vm VM, inv *Inventory, ds *Datastore, free map[ref]int64) (*Host, string) {
	stores := vm.Datastores
	if ds != nil {
		stores = []ref{ds.Ref}
	}
	seen := map[ref]bool{}
	var best *Host
	for i := range inv.Target.Hosts {
		h := &inv.Target.Hosts[i]
		ok := true
		for _, n := range vm.Networks {
			seen[n] = seen[n] || h.Networks[n]
			ok = ok && h.Networks[n]
		}
		for _, d := range stores {
			seen[d] = seen[d] || h.Datastores[d]
			ok = ok && h.Datastores[d]
		}
		if ok && (best == nil || free[h.Ref] > free[best.Ref]) {
			best = h
		}
	}
	if best != nil {
		return best, ""
	}
	for _, d := range stores {
		if !seen[d] {
			return nil, fmt.Sprintf("datastore %q not available in destination; choose a datastore there", inv.Names[d])
		}
	}
	for _, n := range vm.Networks {
		if !seen[n] {
			return nil, fmt.Sprintf("network %q not available in destination", inv.Names[n])
		}
	}
	return nil, "no single destination host has all the VM's networks and datastores"
}
