package platform

import (
	"encoding/json"
	"testing"

	"github.com/zeropsio/zerops-go/types/enum"
)

// witness: internal/platform/service_status.go | "ACTION_FAILED", → "ACTIONFAILED",
func TestReadServiceStatus_SSWords_EveryZeropsWordAndNoOther(t *testing.T) {
	t.Parallel()
	list := []struct {
		sdk  enum.ServiceStackStatusEnum
		word string
	}{
		{enum.ServiceStackStatusEnumNew, "NEW"},
		{enum.ServiceStackStatusEnumCreating, "CREATING"},
		{enum.ServiceStackStatusEnumActive, "ACTIVE"},
		{enum.ServiceStackStatusEnumStopping, "STOPPING"},
		{enum.ServiceStackStatusEnumStopped, "STOPPED"},
		{enum.ServiceStackStatusEnumStarting, "STARTING"},
		{enum.ServiceStackStatusEnumRestarting, "RESTARTING"},
		{enum.ServiceStackStatusEnumReloading, "RELOADING"},
		{enum.ServiceStackStatusEnumDeleting, "DELETING"},
		{enum.ServiceStackStatusEnumDeleted, "DELETED"},
		{enum.ServiceStackStatusEnumFailed, "FAILED"},
		{enum.ServiceStackStatusEnumActionFailed, "ACTION_FAILED"},
		{enum.ServiceStackStatusEnumUpgrading, "UPGRADING"},
		{enum.ServiceStackStatusEnumReadyToDeploy, "READY_TO_DEPLOY"},
		{enum.ServiceStackStatusEnumServiceCreating, "SERVICE_CREATING"},
		{enum.ServiceStackStatusEnumServiceActive, "SERVICE_ACTIVE"},
		{enum.ServiceStackStatusEnumServiceStopping, "SERVICE_STOPPING"},
		{enum.ServiceStackStatusEnumServiceStopped, "SERVICE_STOPPED"},
		{enum.ServiceStackStatusEnumServiceStarting, "SERVICE_STARTING"},
		{enum.ServiceStackStatusEnumServiceRestarting, "SERVICE_RESTARTING"},
		{enum.ServiceStackStatusEnumServiceReloading, "SERVICE_RELOADING"},
		{enum.ServiceStackStatusEnumServiceDeleting, "SERVICE_DELETING"},
		{enum.ServiceStackStatusEnumServiceDeleted, "SERVICE_DELETED"},
		{enum.ServiceStackStatusEnumServiceFailed, "SERVICE_FAILED"},
		{enum.ServiceStackStatusEnumServiceActionFailed, "SERVICE_ACTION_FAILED"},
		{enum.ServiceStackStatusEnumServiceRepairing, "SERVICE_REPAIRING"},
		{enum.ServiceStackStatusEnumServiceContainerFailed, "SERVICE_CONTAINER_FAILED"},
		{enum.ServiceStackStatusEnumServiceMovingContainer, "SERVICE_MOVING_CONTAINER"},
		{enum.ServiceStackStatusEnumServiceUpgrading, "SERVICE_UPGRADING"},
		{enum.ServiceStackStatusEnumServiceScaling, "SERVICE_SCALING"},
		{enum.ServiceStackStatusEnumServiceRepairFailed, "SERVICE_REPAIR_FAILED"},
		{enum.ServiceStackStatusEnumRepairing, "REPAIRING"},
		{enum.ServiceStackStatusEnumContainerFailed, "CONTAINER_FAILED"},
		{enum.ServiceStackStatusEnumMovingContainer, "MOVING_CONTAINER"},
		{enum.ServiceStackStatusEnumScaling, "SCALING"},
		{enum.ServiceStackStatusEnumRepairFailed, "REPAIR_FAILED"},
	}
	seen := map[ServiceWord]string{}
	for _, tc := range list {
		got := ReadServiceStatus(tc.sdk.String())
		if !got.Known() || got.Word().String() != tc.word || got.String() != tc.word {
			t.Errorf("%s reads as %v (%q), want the list's word", tc.word, got.Word(), got.String())
		}
		if other, dup := seen[got.Word()]; dup {
			t.Errorf("%s and %s read as one word", tc.word, other)
		}
		seen[got.Word()] = tc.word
		if got.Is(got.Word()) != true {
			t.Errorf("%s does not match its own word", tc.word)
		}
	}
	running := ReadServiceStatus("RUNNING")
	if running.Known() || running.String() != "RUNNING" || running.Is(ServiceWordUnknown) {
		t.Errorf("RUNNING = %v %q, want unknown carrying RUNNING and matching no word", running.Word(), running.String())
	}
	if (&ServiceStack{Status: running}).IsLive() || !(&ServiceStack{Status: ReadServiceStatus("ACTIVE")}).IsLive() {
		t.Error("IsLive: want ACTIVE live and RUNNING not")
	}
}

// witness: internal/platform/service_status.go | out, err := json.Marshal(s.got) → out, err := json.Marshal(s.word.String())
func TestServiceStatusJSON_SSWire_TheWordZeropsSentRoundTrips(t *testing.T) {
	t.Parallel()
	for _, word := range []string{"READY_TO_DEPLOY", "SOME_NEW_WORD"} {
		in := ServiceStack{Name: "app", Status: ReadServiceStatus(word)}
		raw, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		var wire struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal(raw, &wire); err != nil || wire.Status != word {
			t.Errorf("%s crosses JSON as %q (%v), want %q", word, wire.Status, err, word)
		}
		var back ServiceStack
		if err := json.Unmarshal(raw, &back); err != nil || back.Status != in.Status {
			t.Errorf("%s reads back as %v %q, want %v %q", word, back.Status.Word(), back.Status.String(), in.Status.Word(), word)
		}
	}
}
