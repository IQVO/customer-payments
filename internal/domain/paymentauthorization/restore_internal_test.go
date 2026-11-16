package paymentauthorization

import "testing"

// pendingGroups builds one PENDING allocation per group number, in the order given.
func pendingGroups(groups ...int) []Allocation {
	var out []Allocation
	for _, g := range groups {
		out = append(out, Allocation{GroupNo: g, AmountMinor: 100, State: AllocPending})
	}
	return out
}

// checkAllocStates is the second line of defence behind Check, which already
// refuses a repeated group: it must refuse one on its own, so the ordering rule
// is pinned directly here rather than through Restore.
func TestCheckAllocStatesRefusesARepeatedGroup(t *testing.T) {
	if err := checkAllocStates(pendingGroups(1, 2)); err != nil {
		t.Fatalf("ordered groups: %v", err)
	}
	if err := checkAllocStates(pendingGroups(1, 1)); err == nil {
		t.Error("a repeated group number was accepted")
	}
	if err := checkAllocStates(pendingGroups(2, 1)); err == nil {
		t.Error("unordered group numbers were accepted")
	}
}
