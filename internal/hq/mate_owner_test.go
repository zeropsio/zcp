package hq

import "testing"

// witness: internal/hq/mate_state.go | decodeMateFact(state, fields, "ownerUserId", &state.facts.OwnerUserID, false, true) → _ = fields
func TestMateState_MSOwner_TheOwnerHQSendsIsRead(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, field, want string }{
		{"an owner", `,"ownerUserId":"u-dana"`, "u-dana"},
		{"none", `,"ownerUserId":null`, ""},
		{"an older HQ", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			read, err := decodeMateAnswer([]byte(`{"mate":{"rev":1,"projectId":"p1","chief":null`+tc.field+`}}`), "p1", MatePartChief)
			if err != nil {
				t.Fatal(err)
			}
			if owner, err := read.Owner(); err != nil || owner != tc.want {
				t.Errorf("Owner() = %q, %v; want %q", owner, err, tc.want)
			}
		})
	}
}
