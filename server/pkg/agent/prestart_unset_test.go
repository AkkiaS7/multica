package agent

import (
	"slices"
	"testing"
)

func TestMergeEnvDropsPrestartUnsetKeys(t *testing.T) {
	base := []string{"KEEP=1", "DROP=1", "ALSO_DROP=1"}
	extra := map[string]string{PrestartUnsetEnvKey: "DROP\nALSO_DROP", "NEW": "2"}
	got := mergeEnv(base, extra)
	slices.Sort(got)
	if want := []string{"KEEP=1", "NEW=2"}; !slices.Equal(got, want) {
		t.Fatalf("mergeEnv = %v, want %v", got, want)
	}
	if extra[PrestartUnsetEnvKey] == "" {
		t.Fatal("mergeEnv must not mutate the caller's map")
	}
}
