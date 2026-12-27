package platform

// RunWord answers one question of a service: does it run, by what Zerops
// says? Whether it answers, whether a person may start it and how its last
// deploy ended are other questions.
type RunWord uint8

const (
	// RunNotKnown is no word read, one outside Zerops' list, or a service
	// whose code nobody proved. It is neither up nor down.
	RunNotKnown RunWord = iota
	RunRunning
	// RunStarting is on its way up.
	RunStarting
	// RunChanging comes back by itself: a restart, an upgrade, a repair, a move.
	RunChanging
	RunStopping
	// RunStopped is the one word a start is offered on.
	RunStopped
	RunFailed
	// RunEmpty never had a version.
	RunEmpty
	RunGone
)

// runWords names each word as testdata/runs-cases.json spells it.
var runWords = [...]string{
	RunNotKnown: "not known",
	RunRunning:  "running",
	RunStarting: "starting",
	RunChanging: "changing",
	RunStopping: "stopping",
	RunStopped:  "stopped",
	RunFailed:   "failed",
	RunEmpty:    "empty",
	RunGone:     "gone",
}

func (w RunWord) String() string { return runWords[w] }

// stands is what each word of Zerops' list says by itself. HQ and Mate's web
// hold the same table, and runs-cases.json holds the three together.
var stands = [len(serviceWords)]RunWord{
	ServiceWordUnknown:                  RunNotKnown,
	ServiceStatusNew:                    RunStarting,
	ServiceStatusCreating:               RunStarting,
	ServiceStatusActive:                 RunRunning,
	ServiceStatusStopping:               RunStopping,
	ServiceStatusStopped:                RunStopped,
	ServiceStatusStarting:               RunStarting,
	ServiceStatusRestarting:             RunChanging,
	ServiceStatusReloading:              RunChanging,
	ServiceStatusDeleting:               RunGone,
	ServiceStatusDeleted:                RunGone,
	ServiceStatusFailed:                 RunFailed,
	ServiceStatusActionFailed:           RunFailed,
	ServiceStatusUpgrading:              RunChanging,
	ServiceStatusReadyToDeploy:          RunEmpty,
	ServiceStatusServiceCreating:        RunStarting,
	ServiceStatusServiceActive:          RunRunning,
	ServiceStatusServiceStopping:        RunStopping,
	ServiceStatusServiceStopped:         RunStopped,
	ServiceStatusServiceStarting:        RunStarting,
	ServiceStatusServiceRestarting:      RunChanging,
	ServiceStatusServiceReloading:       RunChanging,
	ServiceStatusServiceDeleting:        RunGone,
	ServiceStatusServiceDeleted:         RunGone,
	ServiceStatusServiceFailed:          RunFailed,
	ServiceStatusServiceActionFailed:    RunFailed,
	ServiceStatusServiceRepairing:       RunChanging,
	ServiceStatusServiceContainerFailed: RunFailed,
	ServiceStatusServiceMovingContainer: RunChanging,
	ServiceStatusServiceUpgrading:       RunChanging,
	ServiceStatusServiceScaling:         RunRunning,
	ServiceStatusServiceRepairFailed:    RunFailed,
	ServiceStatusRepairing:              RunChanging,
	ServiceStatusContainerFailed:        RunFailed,
	ServiceStatusMovingContainer:        RunChanging,
	ServiceStatusScaling:                RunRunning,
	ServiceStatusRepairFailed:           RunFailed,
}

// Stands is whether the service's containers run, by its status alone. It is
// the whole answer for one that needs no code: a managed service, a pool.
func (s ServiceStatus) Stands() RunWord { return stands[s.word] }

// ServiceWork is the process that moves the service now.
type ServiceWork uint8

const (
	WorkNone ServiceWork = iota
	WorkStart
	WorkStop
	WorkRestart
)

// Runs is whether a service that serves code runs it. A container up with no
// version ever is empty. One up on the startWithoutCode placeholder is not
// known: files copied into it may serve.
func (s *ServiceStack) Runs(work ServiceWork) RunWord {
	word := s.Status.Stands()
	if word != RunGone && work == WorkStart {
		return RunStarting
	}
	if word != RunRunning {
		return word
	}
	switch {
	case work == WorkStop:
		return RunStopping
	case work == WorkRestart:
		return RunChanging
	case s.HasDeployedCode():
		return RunRunning
	case s.ActiveAppVersion.IsStartWithoutCode():
		return RunNotKnown
	}
	return RunEmpty
}
