package tools

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
)

func receiverWords(t *testing.T, facts string) (string, string) {
	t.Helper()
	var peer hq.Peer
	var sent hq.SentMessage
	for _, dst := range []any{&peer, &sent} {
		if err := json.Unmarshal([]byte(facts), dst); err != nil {
			t.Fatal(err)
		}
	}
	return peerLines([]hq.Peer{peer}, "", ""), sentWords(sent)
}

// witness: internal/tools/mate_stands.go | case "handing_over": → case "handover":
func TestMateStands_MMStanding_ListAndSendAgree(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ act, link, status, state, advice string }{
		{"being_deleted", "up", "", "being deleted", "It is being deleted. HQ holds the message. Delivery is uncertain."},
		{"being_made", "never", "", "being made", "It is being made. HQ holds the message until it can receive it."},
		{"making_stopped", "never", "", "setup stopped", "Its setup stopped. A person must see to its setup on its page in Mate before it can receive the message."},
		{"stopping", "up", "", "being stopped", "It is being stopped. A person must start it on its page in Mate. Tell the person."},
		{"no_computer", "never", "", "has no computer", "It has no computer. A person must set it up before it can receive the message."},
		{"handing_over", "key_refused", "", "being handed over", "It is being handed over. HQ holds the message until it can receive it."},
		{"starting", "down", "STOPPED", "starting", "It is starting. HQ holds the message until it returns."},
		{"restarting", "down", "STOPPED", "restarting", "It is restarting. HQ holds the message until it returns."},
		{"", "key_refused", "STOPPED", "stopped", "It is stopped and its key was refused. An Owner or Admin must give the key access to its project again or hand the Mate over. Then a person must start it on its page in Mate."},
		{"", "update", "STOPPING", "being stopped", "It is being stopped. A person must start it on its page in Mate. Tell the person."},
		{"", "down", "STARTING", "starting", "It is starting. HQ holds the message until it returns."},
		{"", "down", "FAILED", "its computer failed", "Its computer failed. A person can restart it on its page in Mate."},
		{"", "key_refused", "ACTIVE", "cannot connect because its key was refused", "It cannot connect because its key was refused. An Owner or Admin must give the key access to its project again or hand the Mate over."},
		{"", "update", "RUNNING", "updating", "It is updating. HQ holds the message until it returns."},
		{"", "restart", "ACTIVE", "restarting", "It is restarting. HQ holds the message until it returns."},
		{"", "down", "RUNNING", "not answering, though its computer runs", "It is not answering. HQ holds the message until it returns."},
		{"", "never", "", "not answering", "It is not answering. HQ holds the message until it returns."},
		{"", "needs_update", "", "needs an update", "It needs an update, so it gets the message once it updates. Its answer comes back here then."},
	} {
		t.Run(tc.state, func(t *testing.T) {
			t.Parallel()
			facts := map[string]any{"act": nil, "link": tc.link, "delivery": "on-wake", "receives": true}
			if tc.act != "" {
				facts["act"] = tc.act
			}
			if tc.link == "needs_update" {
				facts["delivery"] = "on-update"
				facts["receives"] = false
				facts["awake"] = true
			}
			if tc.status != "" {
				facts["computer"] = hq.MateComputer{Project: "ACTIVE", Containers: []hq.MateContainer{{Status: tc.status}}}
			}
			raw, err := json.Marshal(facts)
			if err != nil {
				t.Fatal(err)
			}
			line, note := receiverWords(t, string(raw))
			if !strings.Contains(line, ": "+tc.state+";") || !strings.Contains(note, tc.advice) {
				t.Errorf("list %q, send %q", line, note)
			}
		})
	}
	_, note := receiverWords(t, `{"act":null,"link":"down","delivery":"on-update","computer":{"project":"ACTIVE","containers":[{"id":"a","status":"RUNNING"}]}}`)
	if !strings.Contains(note, "It is not answering. HQ holds the message until it updates.") {
		t.Errorf("silent and out of date: %q", note)
	}
}

// witness: internal/hq/messages.go | if len(c.Containers) == 1 { → if len(c.Containers) > 0 {
// witness: internal/tools/mate_messages.go | standing := mateStands(mateStandingInput{ → sent.ComputerServiceID = ""; standing := mateStands(mateStandingInput{
func TestMateStands_MMUnknown_OnlyACompleteEmptyListingProvesAbsence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ computer, state string }{
		{`null`, "not answering"},
		{`{"project":"ACTIVE"}`, "not answering"},
		{`{"project":"ACTIVE","containers":[]}`, "has no computer"},
		{`{"project":"ACTIVE","containers":[{"id":"a","status":"STOPPED"},{"id":"b","status":"ACTIVE"}]}`, "not answering"},
		{`{"project":"ACTIVE","containers":[{"id":"b","status":"STOPPED"}]}`, "stopped"},
		{`{"project":"ACTIVE","containers":[{"id":"a","status":"ACTIVE"},{"id":"s","status":"STOPPED"}]}`, "stopped"},
	} {
		line, note := receiverWords(t, `{"act":null,"link":"down","delivery":"on-wake","receives":true,"computerServiceId":"s","computer":`+tc.computer+`}`)
		advice := tc.state
		if tc.state == "stopped" {
			advice = "A person must start it on its page in Mate."
		}
		if !strings.Contains(line, ": "+tc.state+";") || !strings.Contains(note, advice) {
			t.Errorf("%s gave %q and %q", tc.computer, line, note)
		}
	}
}
