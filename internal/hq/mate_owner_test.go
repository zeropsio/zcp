package hq

import "testing"

// witness: internal/hq/mate_state.go | decodeMateFact(state, fields, "ownerUserId", &state.facts.OwnerUserID, false, true) → _ = fields
func TestMateState_MSOwner_TheOwnerHQSendsIsRead(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, field, want string }{
		{"an owner", `,"ownerUserId":"u-dana"`, "u-dana"},
		{"none", `,"ownerUserId":null`, ""},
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

// MS-OWNNAME: a Mate's own name is what follows its application's name.
// witness: internal/hq/mate_state_facts.go | name = strings.TrimPrefix(name, *app+" - ") → _ = *app
func TestMateState_MSOwnName_WithoutItsApplications(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, app, want string }{
		{"Shop - Ellis", `"Shop"`, "Ellis"},
		{"Shop - Robin - East", `"Shop"`, "Robin - East"},
		{"Robin - East", `null`, "Robin - East"},
		{"Ellis", `"Shop"`, "Ellis"},
		{"Shop - ", `"Shop"`, "Shop -"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			read, err := decodeMateAnswer([]byte(`{"mate":{"rev":1,"projectId":"p1","name":"`+tc.name+`","appName":`+tc.app+`}}`), "p1", MatePartApp)
			if err != nil {
				t.Fatal(err)
			}
			state, err := read.State()
			if err != nil {
				t.Fatal(err)
			}
			if own, err := state.OwnName(); err != nil || own != tc.want {
				t.Errorf("OwnName() = %q, %v; want %q", own, err, tc.want)
			}
		})
	}
}
