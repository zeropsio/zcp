package topology

import (
	"slices"
	"testing"
)

// witness: internal/topology/preview.go | part := strings.TrimSuffix(stage, "stage") → part := stage
// witness: internal/topology/preview.go | for try := 1; try <= 9; try++ { → for try := 1; try <= 8; try++ {
func TestPreviewServiceName_CPName_FitsAndAvoidsTakenNames(t *testing.T) {
	t.Parallel()
	all := []string{"apic15", "apic15x2", "apic15x3", "apic15x4", "apic15x5", "apic15x6", "apic15x7", "apic15x8"}
	for _, tc := range []struct {
		name, stage string
		number      int
		taken       []string
		want        string
		ok          bool
	}{
		{name: "a stage", stage: "apistage", number: 15, want: "apic15", ok: true},
		{name: "a part named without stage", stage: "web", number: 3, want: "webc3", ok: true},
		{name: "a long part is cut from its end", stage: "averyveryverylongpartnamestage", number: 1234, want: "averyveryverylongparc1234", ok: true},
		{name: "a taken name", stage: "apistage", number: 15, taken: []string{"apic15"}, want: "apic15x2", ok: true},
		{name: "the ninth name", stage: "apistage", number: 15, taken: all, want: "apic15x9", ok: true},
		{name: "all nine taken", stage: "apistage", number: 15, taken: append(slices.Clone(all), "apic15x9")},
	} {
		got, ok := PreviewServiceName(tc.stage, tc.number, func(name string) bool { return slices.Contains(tc.taken, name) })
		if got != tc.want || ok != tc.ok || len(got) > 25 {
			t.Errorf("%s: name = %q, %t; want %q, %t", tc.name, got, ok, tc.want, tc.ok)
		}
	}
}

// witness: internal/topology/preview.go | mark.Role != PreviewChanged && mark.Role != PreviewCaller → mark.Role == ""
// witness: internal/topology/preview.go | decoder.DisallowUnknownFields() → decoder.UseNumber()
func TestParsePreviewMark_CPMark_OnlyAWholeMarkReads(t *testing.T) {
	t.Parallel()
	want := PreviewMark{Number: 15, Part: "apistage", Role: PreviewChanged}
	if got, ok := ParsePreviewMark(want.Encode()); !ok || got != want {
		t.Fatalf("encoded mark reads %+v, %t", got, ok)
	}
	if encoded := want.Encode(); encoded != `{"number":15,"part":"apistage","role":"changed"}` {
		t.Fatalf("encoded = %s", encoded)
	}
	want.App = "app"
	if got, ok := ParsePreviewMark(want.Encode()); !ok || got != want {
		t.Fatalf("a mark naming its application reads %+v, %t", got, ok)
	}
	for _, value := range []string{
		`{"number":15,"part":"apistage","role":"owner"}`,
		`{"number":0,"part":"apistage","role":"caller"}`,
		`{"number":15,"role":"caller"}`,
		`{"number":15,"part":"apistage","role":"caller","extra":1}`,
		`{"number":15,"part":"apistage","role":"caller"} {}`,
		`preview`,
	} {
		if mark, ok := ParsePreviewMark(value); ok {
			t.Errorf("%s reads as mark %+v", value, mark)
		}
	}
}

// witness: internal/topology/preview.go | m.App != "" && m.App != app → m.App != app
// witness: internal/topology/preview.go | m.App != "" && m.App != app → false
// witness: internal/topology/preview.go | return m.Number == number && !m.Elsewhere(app) → return !m.Elsewhere(app)
func TestPreviewMark_CPMarkOf_AChangeIsItsApplicationsNumber(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		app    string
		number int
		want   bool
	}{{"app", 15, true}, {"", 15, true}, {"former", 15, false}, {"app", 16, false}, {"", 16, false}} {
		if got := (PreviewMark{Number: tc.number, App: tc.app}).Of("app", 15); got != tc.want {
			t.Errorf("a mark of #%d in %q is #15 of app: %t, want %t", tc.number, tc.app, got, tc.want)
		}
	}
}

// witness: internal/topology/app_version_name.go | return short != "" && strings.HasPrefix(commit, short) → return short != "" && false
// witness: internal/topology/app_version_name.go | if IsCommitID(name) { → if false {
// witness: internal/topology/app_version_name.go | len(short) != shortCommitLen || → len(short) > shortCommitLen ||
func TestVersionBuiltFrom_CPBuiltFrom_NamesOfEveryDeployOfTheCommit(t *testing.T) {
	t.Parallel()
	const main = "5e0d1c3b9a8f7e6d5c4b3a2918071625f4e3d2c1"
	for _, tc := range []struct {
		name string
		want bool
	}{
		{"zcp " + main, true},
		{main, true},
		{"main 5e0d1c3", true},
		{"commit 5e0d1c3", true},
		{"feature/cart 5e0d1c3", true},
		{"main 5e0d1c3-dirty", false},
		{"main b87012c", false},
		{"main 5e0d1c", false},
		{"zcp " + "b" + main[1:], false},
		{"preview 0123456789abcdef0123456789abcdef", false},
		{"5e0d1c3", false},
		{"", false},
	} {
		if got := VersionBuiltFrom(tc.name, main); got != tc.want {
			t.Errorf("VersionBuiltFrom(%q) = %t, want %t", tc.name, got, tc.want)
		}
	}
}
