package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
)

var messagePeers = []hq.Peer{
	{ProjectID: "p-shop", ProjectName: "shop - Rhea", MateName: "Rhea", Awake: true, Receives: true, SignedIn: true},
	{ProjectID: "p-blog", ProjectName: "blog - Milo", MateName: "Milo", Receives: true},
	{ProjectID: "p-docs", ProjectName: "docs - Milo", MateName: "Milo", Awake: true, Receives: true, SignedIn: true},
}

// witness: internal/tools/mate_messages.go | strings.EqualFold(p.MateName, to) → p.MateName == to
func TestResolvePeer_MateNameInAnyCase_NamesThatMate(t *testing.T) {
	t.Parallel()
	peer, refusal := resolvePeer(messagePeers, " rhea ")
	if refusal != "" || peer.ProjectID != "p-shop" {
		t.Errorf("resolvePeer = %+v, %q; want p-shop and no refusal", peer, refusal)
	}
}

// witness: internal/tools/mate_messages.go | case len(matches) == 1: → case len(matches) >= 1:
func TestResolvePeer_NameSeveralMatesGoBy_SendsToNone(t *testing.T) {
	t.Parallel()
	peer, refusal := resolvePeer(messagePeers, "Milo")
	if refusal == "" || peer.ProjectID != "" {
		t.Errorf("resolvePeer = %+v, %q; want no Mate and a refusal listing the candidates", peer, refusal)
	}
}

// witness: internal/tools/mate_messages.go | if chief != "" && p.ProjectID == chief { → if chief != "" && p.ProjectID != chief {
func TestListMates_PersonsChiefAmongThem_IsNamedTheChief(t *testing.T) {
	t.Parallel()
	for _, line := range strings.Split(listMates(messagePeers, "p-blog"), "\n")[1:] {
		if got, want := strings.Contains(line, "Chief"), strings.HasSuffix(line, "projectId p-blog"); got != want {
			t.Errorf("line %q names the Chief = %v, want %v", line, got, want)
		}
	}
}

// witness: internal/tools/mate_messages.go | errors.Is(err, fs.ErrNotExist) → errors.Is(err, fs.ErrExist)
// witness: internal/tools/mate_messages.go | turn.message = strings.TrimSpace(lines[0]) → turn.message = strings.TrimSpace(string(raw))
func TestMessageServing_MMServing_TheServingFileAtTheSendNamesTheChain(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write := func(name, body string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	for _, tc := range []struct {
		name    string
		path    string
		set     bool
		want    string
		refused bool
	}{
		{name: "a message's turn", path: write("served", "m-41\n"), set: true, want: `{"to":"p-shop","words":"w","serving":{"message":"m-41"}}`},
		{name: "an ask's turn", path: write("ask", "m-42\nask\n"), set: true, want: `{"to":"p-shop","words":"w","serving":{"message":"m-42"}}`},
		{name: "a person's turn", path: write("empty", ""), set: true, want: `{"to":"p-shop","words":"w","serving":{}}`},
		{name: "no file yet", path: filepath.Join(dir, "absent"), set: true, want: `{"to":"p-shop","words":"w","serving":{}}`},
		{name: "a server that says nothing", set: false, want: `{"to":"p-shop","words":"w"}`},
		{name: "an unreadable file", path: dir, set: true, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			serving, named, err := messageServing(tc.path, tc.set)
			if tc.refused {
				if err == nil {
					t.Fatalf("serving = %+v, want a refusal", serving)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			msg := hq.MessageSend{To: "p-shop", Words: "w"}
			if named {
				msg.Serving = &serving
			}
			body, err := json.Marshal(msg)
			if err != nil {
				t.Fatal(err)
			}
			if string(body) != tc.want {
				t.Errorf("body = %s, want %s", body, tc.want)
			}
		})
	}
}
