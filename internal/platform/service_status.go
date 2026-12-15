package platform

import (
	"encoding/json"
	"fmt"
)

// ServiceStatus is a service stack's status as Zerops lists it: one of the
// words of the Zerops service-stack status list, or unknown carrying the word
// it got. ReadServiceStatus is its one decoder; a decision reads its exact
// words through Is or Word, so a comparison against a word outside the list
// does not compile.
type ServiceStatus struct {
	word ServiceWord
	got  string
}

// ServiceWord is one word of the Zerops service-stack status list
// (zerops-go enum.ServiceStackStatusEnum); ServiceWordUnknown is any other.
type ServiceWord uint8

// The service-stack status list, in the order Zerops publishes it.
const (
	ServiceWordUnknown ServiceWord = iota
	ServiceStatusNew
	ServiceStatusCreating
	ServiceStatusActive
	ServiceStatusStopping
	ServiceStatusStopped
	ServiceStatusStarting
	ServiceStatusRestarting
	ServiceStatusReloading
	ServiceStatusDeleting
	ServiceStatusDeleted
	ServiceStatusFailed
	ServiceStatusActionFailed
	ServiceStatusUpgrading
	ServiceStatusReadyToDeploy
	ServiceStatusServiceCreating
	ServiceStatusServiceActive
	ServiceStatusServiceStopping
	ServiceStatusServiceStopped
	ServiceStatusServiceStarting
	ServiceStatusServiceRestarting
	ServiceStatusServiceReloading
	ServiceStatusServiceDeleting
	ServiceStatusServiceDeleted
	ServiceStatusServiceFailed
	ServiceStatusServiceActionFailed
	ServiceStatusServiceRepairing
	ServiceStatusServiceContainerFailed
	ServiceStatusServiceMovingContainer
	ServiceStatusServiceUpgrading
	ServiceStatusServiceScaling
	ServiceStatusServiceRepairFailed
	ServiceStatusRepairing
	ServiceStatusContainerFailed
	ServiceStatusMovingContainer
	ServiceStatusScaling
	ServiceStatusRepairFailed
)

// serviceWords is each word's spelling on the wire, indexed by ServiceWord.
var serviceWords = [...]string{
	ServiceWordUnknown:                  "",
	ServiceStatusNew:                    "NEW",
	ServiceStatusCreating:               "CREATING",
	ServiceStatusActive:                 "ACTIVE",
	ServiceStatusStopping:               "STOPPING",
	ServiceStatusStopped:                "STOPPED",
	ServiceStatusStarting:               "STARTING",
	ServiceStatusRestarting:             "RESTARTING",
	ServiceStatusReloading:              "RELOADING",
	ServiceStatusDeleting:               "DELETING",
	ServiceStatusDeleted:                "DELETED",
	ServiceStatusFailed:                 "FAILED",
	ServiceStatusActionFailed:           "ACTION_FAILED",
	ServiceStatusUpgrading:              "UPGRADING",
	ServiceStatusReadyToDeploy:          "READY_TO_DEPLOY",
	ServiceStatusServiceCreating:        "SERVICE_CREATING",
	ServiceStatusServiceActive:          "SERVICE_ACTIVE",
	ServiceStatusServiceStopping:        "SERVICE_STOPPING",
	ServiceStatusServiceStopped:         "SERVICE_STOPPED",
	ServiceStatusServiceStarting:        "SERVICE_STARTING",
	ServiceStatusServiceRestarting:      "SERVICE_RESTARTING",
	ServiceStatusServiceReloading:       "SERVICE_RELOADING",
	ServiceStatusServiceDeleting:        "SERVICE_DELETING",
	ServiceStatusServiceDeleted:         "SERVICE_DELETED",
	ServiceStatusServiceFailed:          "SERVICE_FAILED",
	ServiceStatusServiceActionFailed:    "SERVICE_ACTION_FAILED",
	ServiceStatusServiceRepairing:       "SERVICE_REPAIRING",
	ServiceStatusServiceContainerFailed: "SERVICE_CONTAINER_FAILED",
	ServiceStatusServiceMovingContainer: "SERVICE_MOVING_CONTAINER",
	ServiceStatusServiceUpgrading:       "SERVICE_UPGRADING",
	ServiceStatusServiceScaling:         "SERVICE_SCALING",
	ServiceStatusServiceRepairFailed:    "SERVICE_REPAIR_FAILED",
	ServiceStatusRepairing:              "REPAIRING",
	ServiceStatusContainerFailed:        "CONTAINER_FAILED",
	ServiceStatusMovingContainer:        "MOVING_CONTAINER",
	ServiceStatusScaling:                "SCALING",
	ServiceStatusRepairFailed:           "REPAIR_FAILED",
}

// ReadServiceStatus decodes a service stack status word: the list's word, or
// unknown carrying got.
func ReadServiceStatus(got string) ServiceStatus {
	for w := ServiceWord(1); int(w) < len(serviceWords); w++ {
		if serviceWords[w] == got {
			return ServiceStatus{word: w, got: got}
		}
	}
	return ServiceStatus{word: ServiceWordUnknown, got: got}
}

// Word is the status's word, ServiceWordUnknown when Zerops sent a word
// outside the list.
func (s ServiceStatus) Word() ServiceWord { return s.word }

// Is reports whether the status is one of words.
func (s ServiceStatus) Is(words ...ServiceWord) bool {
	for _, w := range words {
		if w != ServiceWordUnknown && s.word == w {
			return true
		}
	}
	return false
}

// Settling reports a status Zerops passes through on its way to running the
// service (a create, a first deploy, a start, a restart, a reload, an
// upgrade, a repair, a move, a scale): Zerops pushes the service's next
// status on its service-stack update stream, as its GUI follows a service
// turning ACTIVE. A word outside the list is not settling.
func (s ServiceStatus) Settling() bool {
	return s.Is(ServiceStatusNew, ServiceStatusCreating, ServiceStatusReadyToDeploy, ServiceStatusStarting,
		ServiceStatusRestarting, ServiceStatusReloading, ServiceStatusUpgrading, ServiceStatusRepairing,
		ServiceStatusMovingContainer, ServiceStatusScaling, ServiceStatusServiceCreating, ServiceStatusServiceStarting,
		ServiceStatusServiceRestarting, ServiceStatusServiceReloading, ServiceStatusServiceUpgrading,
		ServiceStatusServiceRepairing, ServiceStatusServiceMovingContainer, ServiceStatusServiceScaling)
}

// Known reports whether the status is a word of the list.
func (s ServiceStatus) Known() bool { return s.word != ServiceWordUnknown }

// String is the word as Zerops sent it, known or not.
func (s ServiceStatus) String() string { return s.got }

// MarshalJSON writes the word as Zerops sent it.
func (s ServiceStatus) MarshalJSON() ([]byte, error) {
	out, err := json.Marshal(s.got)
	if err != nil {
		return nil, fmt.Errorf("service status: %w", err)
	}
	return out, nil
}

// UnmarshalJSON decodes a word through ReadServiceStatus.
func (s *ServiceStatus) UnmarshalJSON(data []byte) error {
	var got string
	if err := json.Unmarshal(data, &got); err != nil {
		return fmt.Errorf("service status: %w", err)
	}
	*s = ReadServiceStatus(got)
	return nil
}

// String is the word's spelling on the wire; "" for ServiceWordUnknown.
func (w ServiceWord) String() string {
	if int(w) < len(serviceWords) {
		return serviceWords[w]
	}
	return ""
}
