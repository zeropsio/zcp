package hq

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

// witness: internal/hq/client.go | BuildID: refusal.BuildID, Said: refusal.Words} → BuildID: refusal.BuildID}
// witness: internal/hq/messages.go | 	Unreached []Unreached `json:"unreached"` → 	Unreached []Unreached `json:"-"`
// witness: internal/hq/messages.go | 	Reason      string   `json:"reason"` → 	Reason      string   `json:"-"`
func TestClient_HMUnreached_HQsWordsOnWhoCannotBeAskedReachTheCaller(t *testing.T) {
	t.Parallel()
	const words = "Dana can use this Mate but cannot open the asked Mate's project in Zerops, so this Mate cannot ask it."
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"mates":[{"projectId":"p-blog","projectName":"","mateName":"Milo","awake":true,"receives":true,"signedIn":true}],"unreached":[{"projectId":"p-ops","projectName":"","mateName":"Vera","ownerUserId":"u-jana","ownerName":"Jana","reason":"send","lacking":["Dana"],"words":"`+words+`"}]}`)
			return
		}
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"code":"forbidden","reason":"project_not_reached","lacking":["Dana"],"words":"`+words+`"}`)
	}))
	t.Cleanup(srv.Close)
	client := keyedClient(t, srv)

	peers, err := client.Peers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := PeerList{
		Mates:     []Peer{{ProjectID: "p-blog", MateName: "Milo", Awake: true, Receives: true, SignedIn: true}},
		Unreached: []Unreached{{ProjectID: "p-ops", MateName: "Vera", OwnerUserID: "u-jana", OwnerName: "Jana", Reason: PeerWaitsForSend, Lacking: []string{"Dana"}, Words: words}},
	}
	if !reflect.DeepEqual(peers, want) {
		t.Errorf("peers = %+v, want %+v", peers, want)
	}
	_, err = client.SendMessage(context.Background(), MessageSend{To: "p-ops", Words: "w"})
	var refused *RefusedError
	if !errors.As(err, &refused) || refused.Reason != "project_not_reached" || refused.Said != words {
		t.Errorf("send = %v, want project_not_reached saying HQ's words", err)
	}
}

// witness: internal/hq/client.go | resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated → resp.StatusCode != http.StatusOK
func TestClient_SendMessage_HQsCreatedAnswerIsTheSentMessage(t *testing.T) {
	t.Parallel()
	var call hqCall
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		call = hqCall{r.Method, r.URL.EscapedPath(), r.Header.Get("Authorization"), r.Header.Get("Content-Type"), string(raw)}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":"m-2","chainId":"m-1","hop":2,"to":{"projectId":"p-shop","projectName":"shop - Rhea","mateName":"Rhea"},"delivery":"on-wake"}`)
	}))
	t.Cleanup(srv.Close)

	sent, err := keyedClient(t, srv).SendMessage(context.Background(), MessageSend{
		To: "p-shop", Words: "Which port does the API listen on?",
		Attachment: &MessageAttachment{Title: "the failing request", Text: "GET /api 502"},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := SentMessage{ID: "m-2", ChainID: "m-1", Hop: 2,
		To: MessageTo{ProjectID: "p-shop", ProjectName: "shop - Rhea", MateName: "Rhea"}, Delivery: DeliveryOnWake}
	if sent != want {
		t.Errorf("sent = %+v, want %+v", sent, want)
	}
	wantCall := hqCall{http.MethodPost, "/api/mate/messages", "Project good", "application/json",
		`{"to":"p-shop","words":"Which port does the API listen on?","attachment":{"title":"the failing request","text":"GET /api 502"}}`}
	if call != wantCall {
		t.Errorf("call = %+v, want %+v", call, wantCall)
	}
}

// witness: internal/hq/messages.go | container.ID == r.ComputerServiceID → container.ID != r.ComputerServiceID
func TestMessages_HMMatch_RegisteredServiceDecides(t *testing.T) {
	t.Parallel()
	var peer Peer
	if err := json.Unmarshal([]byte(`{"act":null,"link":"down","computerSeen":"2026-12-30T15:40:02.000Z","computerServiceId":"b","computer":{"id":"p","project":"ACTIVE","containers":[{"id":"a","status":"ACTIVE"},{"id":"b","status":"STOPPED"}]}}`), &peer); err != nil {
		t.Fatal(err)
	}
	if got := peer.ComputerStatus(); got != "STOPPED" || peer.ComputerSeen == nil || peer.Computer.ID != "p" {
		t.Errorf("matched status %q", got)
	}
}

// witness: internal/hq/messages.go | case c.Project != "ACTIVE": → case false:
func TestMessages_HMLegacy_OldAnswersKeepTheirEvidence(t *testing.T) {
	t.Parallel()
	const answer = `{"awake":false,"receives":true,"signedIn":true,"delivery":"on-wake","computer":{"project":"STOPPED","containers":[{"status":"ACTIVE"}]}}`
	var peer Peer
	var sent SentMessage
	for _, out := range []any{&peer, &sent} {
		if err := json.Unmarshal([]byte(answer), out); err != nil {
			t.Fatal(err)
		}
	}
	if peer.Awake || !peer.Receives || !peer.SignedIn || sent.Delivery != DeliveryOnWake || sent.ComputerStatus() != "STOPPED" || peer.ComputerStatus() != "STOPPED" {
		t.Errorf("%+v, %+v", peer, sent)
	}
}
