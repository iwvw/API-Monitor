package modelwhitelist

import (
	"reflect"
	"testing"
)

func TestNormalizeAndContains(t *testing.T) {
	got := Normalize([]string{" b ", "a", "b", "", "  "})
	if !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Fatalf("Normalize = %v", got)
	}
	if Normalize(nil) == nil || len(Normalize(nil)) != 0 {
		t.Fatal("Normalize(nil) must return non-nil empty slice")
	}
	if !Contains(got, "a") || Contains(got, "c") {
		t.Fatalf("Contains unexpected result for %v", got)
	}
}

func TestSubtract(t *testing.T) {
	got := Subtract([]string{"b", "a", "c", "a"}, []string{"b"})
	if !reflect.DeepEqual(got, []string{"a", "c"}) {
		t.Fatalf("Subtract = %v", got)
	}
	if left := Subtract(nil, []string{"a"}); left == nil || len(left) != 0 {
		t.Fatalf("Subtract(nil) = %#v, want non-nil empty", left)
	}
}
