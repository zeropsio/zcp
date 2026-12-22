package links

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func mustLines(t *testing.T, text string) []Line {
	t.Helper()
	f := Parse([]byte(text))
	if f.Unreadable() {
		t.Fatalf("parse %q: %v", text, f.Problems)
	}
	return f.Lines
}

// witness: internal/links/line.go | if slices.Contains(secretNames, strings.ReplaceAll(strings.ToLower(name), "-", "_")) { → if slices.Contains(secretNames, name) {
func TestValidate_LKPath_KeepsAPageOnItsOwnOrigin(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		path string
		ok   bool
	}{
		{"/", true},
		{"/app", true},
		{"/admin/orders?status=open#top", true},
		{"/#/settings", true},
		{"/store?author=ana", true},
		{"admin", false},
		{"//evil.example/x", false},
		{"https://evil.example/", false},
		{"/a/../b", false},
		{"/%2e%2e/secret", false},
		{"/%2F%2Fevil.example", false},
		{"/a\\b", false},
		{"/a b", false},
		{"/x?token=abc", false},
		{"/x?Access-Token=abc", false},
		{"/x?api_key=abc", false},
		{"/#/cb?jwt=abc", false},
		{"/#access_token=abc&state=x", false},
		{"/#state=x&id-token=abc", false},
		{"/account#password", true},
		{"/docs#auth", true},
	} {
		l := Line{Service: "app", Kind: KindPage, Key: "home", Purpose: "app", Path: tt.path}
		err := Validate(l)
		if (err == nil) != tt.ok {
			t.Errorf("path %q: accepted %v, want %v (%v)", tt.path, err == nil, tt.ok, err)
		}
		if err != nil && strings.Contains(err.Error(), "abc") {
			t.Errorf("path %q: the refusal repeats the secret: %v", tt.path, err)
		}
	}
}

// witness: internal/links/project.go | if len(ls) > 1 { → if len(ls) > 2 {
func TestProject_LKDuplicate_NeitherLineIsChosen(t *testing.T) {
	t.Parallel()
	f := Parse([]byte(`{"service":"app","page":"admin","purpose":"admin","path":"/admin"}
{"service":"app","page":"admin","purpose":"admin","path":"/app"}
{"service":"app","page":"store","label":"Store","purpose":"app","path":"/"}
{"service":"app","usual":"store","stated":{"on":"2026-12-16","say":"Store first"}}
{"service":"app","usual":"admin"}
`))
	got := Project(f, "app")
	if got.State != StateConflict {
		t.Fatalf("state %q, want conflict", got.State)
	}
	if got.Usual != nil {
		t.Errorf("usual %+v chosen from two lines", *got.Usual)
	}
	if want := []Page{{Key: "store", Label: "Store", Purpose: "app", Path: "/"}}; !slices.EqualFunc(got.Pages, want, func(a, b Page) bool { return a == b }) {
		t.Errorf("pages %+v, want only the undisputed %+v", got.Pages, want)
	}
	if len(f.Problems) != 2 {
		t.Errorf("problems %v, want one per disputed slot", f.Problems)
	}
}

// witness: internal/links/project.go | out["usual"] = nil → delete(out, "usual")
func TestProject_LKUsual_NullAndAbsentStayDistinct(t *testing.T) {
	t.Parallel()
	f := Parse([]byte(`{"service":"api","page":"docs","purpose":"api","path":"/docs"}
{"service":"api","usual":null,"stated":{"on":"2026-12-16","say":"Keep the API state only"}}
{"service":"shop","name":"Obchod"}
{"service":"web","page":"home","label":"Home","purpose":"app","path":"/"}
`))
	for _, tt := range []struct{ service, want string }{
		{"api", `{"pages":[{"key":"docs","purpose":"api","path":"/docs"}],"state":"described","usual":null,"usualStated":{"on":"2026-12-16","say":"Keep the API state only"}}`},
		{"web", `{"pages":[{"key":"home","label":"Home","purpose":"app","path":"/"}],"state":"described"}`},
		{"shop", `{"name":"Obchod","pages":[],"state":"described"}`},
		{"mailpit", `{"state":"undescribed"}`},
	} {
		got, err := json.Marshal(Project(f, tt.service))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != tt.want {
			t.Errorf("%s: %s, want %s", tt.service, got, tt.want)
		}
	}
}

// witness: internal/links/line.go | return int(s.Kind) - int(o.Kind) → return int(o.Kind) - int(s.Kind)
func TestCanonical_LKCanonical_SortedAndIdempotent(t *testing.T) {
	t.Parallel()
	in := mustLines(t, `{"path":"/admin","purpose":"admin","page":"admin","service":"shop","label":"Admin"}
{"service":"api","usual":null}
{"service":"shop","usual":"admin","stated":{"say":"Admin first","on":"2026-12-16"}}
{"service":"shop","name":"Obchod <&>"}
{"service":"shop","page":"mail","purpose":"tool","port":8025,"server":"mailpit"}
`)
	want := `{"service":"api","usual":null}
{"service":"shop","name":"Obchod <&>"}
{"service":"shop","page":"admin","label":"Admin","purpose":"admin","path":"/admin"}
{"service":"shop","page":"mail","purpose":"tool","path":"/","port":8025,"server":"mailpit"}
{"service":"shop","usual":"admin","stated":{"on":"2026-12-16","say":"Admin first"}}
`
	got := Canonical(in)
	if string(got) != want {
		t.Fatalf("canonical:\n%s\nwant:\n%s", got, want)
	}
	if again := Canonical(mustLines(t, string(got))); string(again) != want {
		t.Errorf("rewriting the written file changed it:\n%s", again)
	}
	recorded, _ := filepath.Glob("testdata/e1/*/*.jsonl")
	for _, file := range recorded {
		if strings.HasSuffix(file, "conflicted.jsonl") {
			continue
		}
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if got := Canonical(mustLines(t, string(data))); string(got) != string(data) {
			t.Errorf("%s is not canonical:\n%s", file, got)
		}
	}
}

const base = `{"service":"app","page":"api","label":"API","purpose":"api","path":"/api"}
{"service":"app","page":"guestbook","label":"Guestbook","purpose":"app","path":"/"}
{"service":"app","usual":"guestbook"}
`

// witness: internal/links/merge.go | 	case tStated: → 	case false:
func TestMerge3_LKMerge_UnitesEditsAndAsksRivalStatedChoices(t *testing.T) {
	t.Parallel()
	usualAdmin := `{"service":"app","usual":"admin","stated":{"on":"2026-12-16","say":"Admin first"}}`
	admin := `{"service":"app","page":"admin","label":"Admin","purpose":"admin","path":"/admin"}`
	for _, tt := range []struct {
		name, base, ours, theirs, want string
		asks                           []Slot
		kept                           string // the side each question says it kept, when given
	}{
		{
			name:   "two Drafts state different usual pages: ask, keep ours",
			base:   base,
			ours:   strings.Replace(base, `"usual":"guestbook"}`, `"usual":"api","stated":{"on":"2026-12-16","say":"API first"}}`, 1),
			theirs: admin + "\n" + strings.Replace(base, `{"service":"app","usual":"guestbook"}`, usualAdmin, 1),
			want:   admin + "\n" + strings.Replace(base, `"usual":"guestbook"}`, `"usual":"api","stated":{"on":"2026-12-16","say":"API first"}}`, 1),
			asks:   []Slot{{Service: "app", Kind: KindUsual}},
		},
		{
			name:   "an agent's path yields to a path a person stated",
			base:   base,
			ours:   strings.Replace(base, `"path":"/api"`, `"path":"/v1"`, 1),
			theirs: strings.Replace(base, `"path":"/api"}`, `"path":"/v2","stated":{"on":"2026-12-16","say":"API at v2"}}`, 1),
			want:   strings.Replace(base, `"path":"/api"}`, `"path":"/v2","stated":{"on":"2026-12-16","say":"API at v2"}}`, 1),
			asks:   []Slot{{Service: "app", Kind: KindPage, Key: "api"}},
			kept:   "theirs",
		},
		{
			name:   "the same words stated on two different paths are two choices: ask, keep ours",
			base:   strings.Replace(base, `"path":"/api"}`, `"path":"/api","stated":{"on":"2026-12-16","say":"Use current API docs"}}`, 1),
			ours:   strings.Replace(base, `"path":"/api"}`, `"path":"/v2","stated":{"on":"2026-12-16","say":"Use current API docs"}}`, 1),
			theirs: strings.Replace(base, `"path":"/api"}`, `"path":"/v3","stated":{"on":"2026-12-16","say":"Preview docs"}}`, 1),
			want:   strings.Replace(base, `"path":"/api"}`, `"path":"/v2","stated":{"on":"2026-12-16","say":"Use current API docs"}}`, 1),
			asks:   []Slot{{Service: "app", Kind: KindPage, Key: "api"}},
			kept:   "ours",
		},
		{
			name:   "a stated label and an agent's path correction: the stated line stays, the path is asked",
			base:   base,
			ours:   strings.Replace(base, `"label":"API","purpose":"api","path":"/api"}`, `"label":"REST","purpose":"api","path":"/api","stated":{"on":"2026-12-16","say":"Call it REST"}}`, 1),
			theirs: strings.Replace(base, `"path":"/api"`, `"path":"/v2"`, 1),
			want:   strings.Replace(base, `"label":"API","purpose":"api","path":"/api"}`, `"label":"REST","purpose":"api","path":"/api","stated":{"on":"2026-12-16","say":"Call it REST"}}`, 1),
			asks:   []Slot{{Service: "app", Kind: KindPage, Key: "api"}},
			kept:   "ours",
		},
		{
			name: "two Drafts add different pages at the same spot: both, no question",
			base: base,
			ours: strings.Replace(base, "\n{\"service\":\"app\",\"page\":\"guestbook\"",
				"\n"+`{"service":"app","page":"docs","purpose":"app","path":"/docs"}`+"\n"+`{"service":"app","page":"guestbook"`, 1),
			theirs: strings.Replace(base, "\n{\"service\":\"app\",\"page\":\"guestbook\"",
				"\n"+`{"service":"app","page":"faq","purpose":"app","path":"/faq"}`+"\n"+`{"service":"app","page":"guestbook"`, 1),
			want: strings.Replace(base, "\n{\"service\":\"app\",\"page\":\"guestbook\"",
				"\n"+`{"service":"app","page":"docs","purpose":"app","path":"/docs"}`+"\n"+`{"service":"app","page":"faq","purpose":"app","path":"/faq"}`+"\n"+`{"service":"app","page":"guestbook"`, 1),
		},
		{
			name:   "a standalone stated choice merged on main reaches a Draft that did not touch it",
			base:   base,
			ours:   strings.Replace(base, `"label":"Guestbook"`, `"label":"Kniha návštěv"`, 1),
			theirs: admin + "\n" + strings.Replace(base, `{"service":"app","usual":"guestbook"}`, usualAdmin, 1),
			want:   admin + "\n" + strings.Replace(strings.Replace(base, `"label":"Guestbook"`, `"label":"Kniha návštěv"`, 1), `{"service":"app","usual":"guestbook"}`, usualAdmin, 1),
		},
		{
			name:   "two Mates making the same edit merge to one line",
			base:   base,
			ours:   admin + "\n" + base,
			theirs: admin + "\n" + base,
			want:   admin + "\n" + base,
		},
		{
			name:   "a path moved on one side and the same page relabelled on the other unite",
			base:   base,
			ours:   strings.Replace(base, `"path":"/api"`, `"path":"/v2/api"`, 1),
			theirs: strings.Replace(base, `"label":"API"`, `"label":"Rozhraní"`, 1),
			want:   strings.Replace(base, `"label":"API","purpose":"api","path":"/api"`, `"label":"Rozhraní","purpose":"api","path":"/v2/api"`, 1),
		},
		{
			name:   "a page a person stated on one side and removed on the other is kept and asked",
			base:   base,
			ours:   strings.Replace(base, `{"service":"app","page":"api","label":"API","purpose":"api","path":"/api"}`+"\n", "", 1),
			theirs: strings.Replace(base, `"path":"/api"}`, `"path":"/api","stated":{"on":"2026-12-16","say":"Keep the API docs"}}`, 1),
			want:   strings.Replace(base, `"path":"/api"}`, `"path":"/api","stated":{"on":"2026-12-16","say":"Keep the API docs"}}`, 1),
			asks:   []Slot{{Service: "app", Kind: KindPage, Key: "api"}},
		},
		{
			name:   "an agent's removal of a page nobody stated stands",
			base:   base,
			ours:   strings.Replace(base, `{"service":"app","page":"api","label":"API","purpose":"api","path":"/api"}`+"\n", "", 1),
			theirs: strings.Replace(base, `"label":"API"`, `"label":"Docs"`, 1),
			want:   strings.Replace(base, `{"service":"app","page":"api","label":"API","purpose":"api","path":"/api"}`+"\n", "", 1),
		},
		{
			name:   "a usual page stated on one side whose page the other side removed keeps the page and is asked",
			base:   base,
			ours:   strings.Replace(base, `{"service":"app","page":"api","label":"API","purpose":"api","path":"/api"}`+"\n", "", 1),
			theirs: strings.Replace(base, `"usual":"guestbook"}`, `"usual":"api","stated":{"on":"2026-12-16","say":"API first"}}`, 1),
			want:   strings.Replace(base, `"usual":"guestbook"}`, `"usual":"api","stated":{"on":"2026-12-16","say":"API first"}}`, 1),
			asks:   []Slot{{Service: "app", Kind: KindPage, Key: "api"}},
			kept:   "theirs",
		},
		{
			name:   "a usual page our Draft stated that main removed keeps our page and says ours",
			base:   admin + "\n" + base,
			ours:   admin + "\n" + strings.Replace(base, `{"service":"app","usual":"guestbook"}`, usualAdmin, 1),
			theirs: base,
			want:   admin + "\n" + strings.Replace(base, `{"service":"app","usual":"guestbook"}`, usualAdmin, 1),
			asks:   []Slot{{Service: "app", Kind: KindPage, Key: "admin"}},
			kept:   "ours",
		},
		{
			name:   "a person's statement stays with the page it confirmed, over an agent's other choice",
			base:   base,
			ours:   strings.Replace(base, `"usual":"guestbook"}`, `"usual":"api"}`, 1),
			theirs: strings.Replace(base, `"usual":"guestbook"}`, `"usual":"guestbook","stated":{"on":"2026-12-16","say":"Guestbook first"}}`, 1),
			want:   strings.Replace(base, `"usual":"guestbook"}`, `"usual":"guestbook","stated":{"on":"2026-12-16","say":"Guestbook first"}}`, 1),
			asks:   []Slot{{Service: "app", Kind: KindUsual}},
			kept:   "theirs",
		},
		{
			name:   "a field two agents changed keeps ours and the other side's other fields stay",
			base:   base,
			ours:   strings.Replace(base, `"path":"/api"`, `"path":"/v1"`, 1),
			theirs: strings.Replace(base, `"label":"API","purpose":"api","path":"/api"`, `"label":"REST","purpose":"api","path":"/v2"`, 1),
			want:   strings.Replace(base, `"label":"API","purpose":"api","path":"/api"`, `"label":"REST","purpose":"api","path":"/v1"`, 1),
		},
		{
			name:   "edits of two services unite",
			base:   base,
			ours:   base + `{"service":"web","name":"Obchod"}` + "\n",
			theirs: strings.Replace(base, `"label":"Guestbook"`, `"label":"Kniha"`, 1),
			want:   strings.Replace(base, `"label":"Guestbook"`, `"label":"Kniha"`, 1) + `{"service":"web","name":"Obchod"}` + "\n",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			merged, questions := Merge3(mustLines(t, tt.base), mustLines(t, tt.ours), mustLines(t, tt.theirs))
			if got := string(Canonical(merged)); got != tt.want {
				t.Errorf("merged:\n%s\nwant:\n%s", got, tt.want)
			}
			asked := make([]Slot, 0, len(questions))
			for _, q := range questions {
				asked = append(asked, q.Slot)
			}
			if !slices.Equal(asked, tt.asks) {
				t.Errorf("asked %v, want %v (%v)", asked, tt.asks, questions)
			}
			for _, q := range questions {
				if tt.kept != "" && side(q) != tt.kept {
					t.Errorf("%v: says kept %s, want %s", q, side(q), tt.kept)
				}
			}
		})
	}
}

// witness: internal/links/diff.go | if !same(first(was), first(is)) { → if first(was) == nil || first(is) == nil {
func TestDiff_LKDiff_NamesTouchedStatedChoices(t *testing.T) {
	t.Parallel()
	old := mustLines(t, `{"service":"app","page":"admin","label":"Admin","purpose":"admin","path":"/app","stated":{"on":"2026-12-16","say":"Admin at /app"}}
{"service":"app","page":"docs","label":"Docs","purpose":"app","path":"/docs"}
{"service":"app","page":"orders","label":"Orders","purpose":"admin","path":"/orders","stated":{"on":"2026-12-15","say":"Show orders"}}
{"service":"app","usual":"admin","stated":{"on":"2026-12-16","say":"Admin first"}}
`)
	now := mustLines(t, `{"service":"app","page":"admin","label":"Admin","purpose":"admin","path":"/admin","stated":{"on":"2026-12-16","say":"Admin at /app"}}
{"service":"app","page":"docs","label":"Documentation","purpose":"app","path":"/docs"}
{"service":"app","page":"status","purpose":"tool","path":"/status"}
{"service":"app","usual":"docs"}
`)
	type row struct {
		slot   string
		stated bool
		text   string
	}
	changes := Diff(old, now)
	got := make([]row, 0, len(changes))
	for _, c := range changes {
		got = append(got, row{c.Slot.String(), c.Stated() != nil, c.String()})
	}
	want := []row{
		{"app page admin", true, "app page admin: path /app → /admin (STATED 2026-12-16 \"Admin at /app\")"},
		{"app page docs", false, "app page docs: label Docs → Documentation"},
		{"app page orders", true, "app page orders: removed (STATED 2026-12-15 \"Show orders\")"},
		{"app page status", false, "app page status: added /status"},
		{"app usual", true, "app usual: usual admin → docs, stated 2026-12-16 Admin first → none (STATED 2026-12-16 \"Admin first\")"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("diff:\n%+v\nwant:\n%+v", got, want)
	}

	// Keeping one of two lines in a slot names the other, with the person's choice it carried.
	twice := mustLines(t, `{"service":"app","usual":"admin","stated":{"on":"2026-12-16","say":"Admin first"}}
{"service":"app","usual":"docs"}
`)
	kept := Set(twice, twice[1])
	changes = Diff(twice, kept)
	if len(changes) != 1 || changes[0].Stated() == nil || changes[0].Now == nil || changes[0].Now.Usual != "docs" {
		t.Errorf("keeping one of two lines: %v, want the stated line named as replaced by docs", changes)
	}
}

// witness: internal/links/merge.go | 			state = markerTheirs → 			state = markerBase
func TestSplitConflict_LKGitmerge_MergesTheRecordedGitConflicts(t *testing.T) {
	t.Parallel()
	read := func(t *testing.T, dir, name string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join("testdata/e1", dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	for _, tt := range []struct {
		dir  string
		want string
		asks int
	}{
		{"rival-usual", read(t, "rival-usual", "theirs.jsonl")[:strings.Index(read(t, "rival-usual", "theirs.jsonl"), "\n")+1] + read(t, "rival-usual", "ours.jsonl"), 1},
		{"same-slot-additions", `{"service":"app","page":"api","label":"API","purpose":"api","path":"/api"}
{"service":"app","page":"docs","label":"Docs","purpose":"app","path":"/docs"}
{"service":"app","page":"faq","label":"FAQ","purpose":"app","path":"/faq"}
{"service":"app","page":"guestbook","label":"Guestbook","purpose":"app","path":"/"}
{"service":"app","usual":"guestbook"}
`, 0},
		{"different-slot-additions", read(t, "different-slot-additions", "merged.jsonl"), 0},
		{"path-move-and-usual", read(t, "path-move-and-usual", "merged.jsonl"), 0},
	} {
		t.Run(tt.dir, func(t *testing.T) {
			t.Parallel()
			b, o, th := read(t, tt.dir, "base.jsonl"), read(t, tt.dir, "ours.jsonl"), read(t, tt.dir, "theirs.jsonl")
			if conflicted, err := os.ReadFile(filepath.Join("testdata/e1", tt.dir, "conflicted.jsonl")); err == nil {
				sb, so, st, found, err := SplitConflict(conflicted)
				if err != nil || !found {
					t.Fatalf("split: found %v, %v", found, err)
				}
				merged, questions := Merge3(mustLines(t, string(sb)), mustLines(t, string(so)), mustLines(t, string(st)))
				if got := string(Canonical(merged)); got != tt.want || len(questions) != tt.asks {
					t.Errorf("merge of Git's conflicted file:\n%s\nwant:\n%s\nquestions %v, want %d", got, tt.want, questions, tt.asks)
				}
			}
			merged, questions := Merge3(mustLines(t, b), mustLines(t, o), mustLines(t, th))
			if got := string(Canonical(merged)); got != tt.want {
				t.Errorf("merged:\n%s\nwant:\n%s", got, tt.want)
			}
			if len(questions) != tt.asks {
				t.Errorf("questions %v, want %d", questions, tt.asks)
			}
		})
	}
	if _, _, _, _, err := SplitConflict([]byte("<<<<<<< a\nx\n=======\ny\n>>>>>>> b\n")); err != ErrNoBase {
		t.Errorf("a conflict without its base: %v, want ErrNoBase", err)
	}
}

// witness: internal/links/project.go | out.Usual = &Opens{} → out.Usual = nil
// witness: internal/links/project.go | out.Usual.Page = *key → out.Usual.Page = ""
func TestLinks_LKWire_PagesReadBackAsWritten(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		pages ServicePages
	}{
		{"no usual choice", ServicePages{State: StateDescribed, Name: "Shop", Pages: []Page{{Key: "store", Purpose: "app", Path: "/"}}}},
		{"opens nowhere", ServicePages{State: StateDescribed, Usual: &Opens{}, Pages: []Page{{Key: "store", Purpose: "app", Path: "/"}}}},
		{"opens a page", ServicePages{State: StateDescribed, Usual: &Opens{Page: "store"}, Pages: []Page{{Key: "store", Purpose: "app", Path: "/"}}}},
		{"undescribed", ServicePages{State: StateUndescribed}},
		{"unknown", ServicePages{State: StateUnknown}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			raw, err := json.Marshal(tc.pages)
			if err != nil {
				t.Fatal(err)
			}
			var got ServicePages
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
			again, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			if string(again) != string(raw) {
				t.Errorf("read back as %s, want %s", again, raw)
			}
		})
	}
}

// witness: internal/links/project.go | if p.State == StateUndescribed { → if p.State == StateUnknown {
// witness: internal/links/project.go | more, p.Pages = len(p.Pages)-pagesLineShown, p.Pages[:pagesLineShown] → more = len(p.Pages) - pagesLineShown
// witness: internal/links/project.go | line = string(runes[:pagesLineMax-1]) + "…" → line = string(runes)
func TestLinks_LKLine_APagesLineNamesThreePagesAndHowManyMore(t *testing.T) {
	t.Parallel()
	page := func(key string) Page { return Page{Key: key, Purpose: "app", Path: "/" + key} }
	long := strings.Repeat("x", 200)
	for _, tc := range []struct {
		name  string
		pages ServicePages
		want  string
	}{
		{"undescribed", ServicePages{State: StateUndescribed}, ""},
		{"opens nowhere", ServicePages{State: StateDescribed, Usual: &Opens{}, UsualStated: &Stated{On: "12-16"}},
			"pages shop: opens nowhere (stated 12-16)"},
		{"five pages", ServicePages{State: StateDescribed, Pages: []Page{page("a"), page("b"), page("c"), page("d"), page("e")}},
			"pages shop: a /a · b /b · c /c · +2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.pages.Line("shop"); got != tc.want {
				t.Errorf("line = %q, want %q", got, tc.want)
			}
		})
	}
	t.Run("a long label", func(t *testing.T) {
		t.Parallel()
		got := ServicePages{State: StateDescribed, Pages: []Page{{Key: "a", Label: long, Purpose: "app", Path: "/"}}}.Line("shop")
		if n := len([]rune(got)); n != 160 || !strings.HasSuffix(got, "…") {
			t.Errorf("line of %d characters %q, want 160 ending in …", n, got)
		}
	})
}
