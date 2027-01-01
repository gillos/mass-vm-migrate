package main

import (
	"slices"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

func TestSortAndHidePoweredOff(t *testing.T) {
	m := newModel(t.Context(), nil, 1)
	inv := &Inventory{VMs: []VM{
		{Name: "a", Power: "poweredOn", DiskBytes: 1 << 30, DiskSize: 50 << 30},
		{Name: "b", Power: "poweredOff", DiskBytes: 9 << 30, DiskSize: 10 << 30},
		{Name: "c", Power: "suspended", DiskBytes: 5 << 30, DiskSize: 90 << 30},
		{Name: "d", Power: "poweredOn", DiskBytes: 5 << 30, DiskSize: 5 << 30},
	}}
	m.Update(inventoryMsg{inv})
	press := func(s string) { m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)}) }
	want := func(names string) {
		t.Helper()
		var got []string
		for _, i := range m.vmList.shown() {
			got = append(got, inv.VMs[i].Name)
		}
		if !slices.Equal(got, strings.Split(names, "")) {
			t.Errorf("shown = %v, want %s", got, names)
		}
	}

	want("abcd")
	press("s")
	want("bcda") // disk used; c and d tie and stay in name order
	press(" ")   // selects b, the row under the cursor
	if !m.vmList.sel[1] || len(m.vmList.sel) != 1 {
		t.Fatalf("selected = %v, want b", m.vmList.sel)
	}
	press("p")
	want("cda")
	if v := m.View(); !strings.Contains(v, "1 not shown") || !strings.Contains(v, "powered-off hidden") {
		t.Errorf("hidden selection not reported:\n%s", v)
	}
	press("s")
	want("cad") // disk size
	m.Update(inventoryMsg{inv})
	want("cad") // a reload keeps both settings
	press("a")
	if m.vmList.sel[1] || len(m.vmList.sel) != 3 {
		t.Errorf("select all took hidden VMs: %v", m.vmList.sel)
	}
	press("s")
	press("p")
	want("abcd")
	t.Log("\n" + m.View())
}
