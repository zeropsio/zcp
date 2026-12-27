package schema

import "testing"

// witness: internal/schema/sync.go | slices.Sort(keys) → _ = slices.IsSorted(keys)
func TestCanonicalJSON_SYAllOf_IgnoresOnlyBranchOrder(t *testing.T) {
	t.Parallel()
	const published = `{"items":[{"allOf":[{"if":{"enum":["a","b"]}},{"allOf":[{"x":1},{"y":2}]}]}]}`
	for _, tc := range []struct {
		name, other string
		same        bool
	}{
		{"branches swapped at both levels", `{"items":[{"allOf":[{"allOf":[{"y":2},{"x":1}]},{"if":{"enum":["a","b"]}}]}]}`, true},
		{"enum order", `{"items":[{"allOf":[{"if":{"enum":["b","a"]}},{"allOf":[{"x":1},{"y":2}]}]}]}`, false},
		{"branch missing", `{"items":[{"allOf":[{"allOf":[{"x":1},{"y":2}]}]}]}`, false},
		{"branch repeated", `{"items":[{"allOf":[{"if":{"enum":["a","b"]}},{"if":{"enum":["a","b"]}},{"allOf":[{"x":1},{"y":2}]}]}]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			want, err := canonicalJSON([]byte(published))
			if err != nil {
				t.Fatal(err)
			}
			got, err := canonicalJSON([]byte(tc.other))
			if err != nil {
				t.Fatal(err)
			}
			if same := string(got) == string(want); same != tc.same {
				t.Errorf("same canonical JSON = %v, want %v\n%s", same, tc.same, got)
			}
		})
	}
}
