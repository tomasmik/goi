package reviews

import (
	"slices"
	"testing"
)

func TestSelectedStudyIDsDropsInvalidAndDuplicateIDs(t *testing.T) {
	selected := []int64{7, 0, 3, 7, -2, 3}
	ids, err := selectedStudyIDs(selected)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ids, []int64{3, 7}) {
		t.Fatalf("ids = %v, want [3 7]", ids)
	}
	if !slices.Equal(selected, []int64{7, 0, 3, 7, -2, 3}) {
		t.Fatalf("input was modified: %v", selected)
	}
	if _, err := selectedStudyIDs([]int64{0, -1}); err == nil {
		t.Fatal("selection without valid IDs was accepted")
	}
}
