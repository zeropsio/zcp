package tools

import (
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
)

type mateStandingInput struct {
	hq.MateReceiver
	awake, receives, signedIn bool
	delivery                  string
}

type mateStanding struct {
	state, condition, advice string
}

func waitingMate(state, condition, advice string) mateStanding {
	return mateStanding{state, condition, condition + " " + advice}
}

func mateStands(in mateStandingInput) mateStanding {
	// HQ reads the computer only of a Mate it has no connection to, so a reading outranks a link still in its reconnect grace.
	live := (in.Link == hq.LinkUp || in.Link == hq.LinkNeedsUpdate) && in.Computer == nil
	if in.Link == "" {
		in = legacyReceiver(in)
		live = in.awake
	}
	const held = "HQ holds the message until it can receive it."
	returning := "HQ holds the message until it returns."
	if in.delivery == hq.DeliveryOnUpdate {
		returning = "HQ holds the message until it updates."
	}
	starting := waitingMate("starting", "It is starting.", returning)
	restarting := waitingMate("restarting", "It is restarting.", returning)
	const start = "A person must start it on its page in Mate. Tell the person."
	const restoreKey = "An Owner or Admin must give the key access to its project again or hand the Mate over."
	switch in.Act {
	case "being_deleted":
		return waitingMate("being deleted", "It is being deleted.", "HQ holds the message. Delivery is uncertain.")
	case "being_made":
		return waitingMate("being made", "It is being made.", held)
	case "making_stopped":
		return waitingMate("setup stopped", "Its setup stopped.", "A person must see to its setup on its page in Mate before it can receive the message.")
	case "stopping":
		return waitingMate("being stopped", "It is being stopped.", start)
	}
	if in.Act == "no_computer" || (!live && in.Computer != nil && in.Computer.Containers != nil && len(in.Computer.Containers) == 0) {
		return waitingMate("has no computer", "It has no computer.", "A person must set it up before it can receive the message.")
	}
	switch in.Act {
	case "handing_over":
		return waitingMate("being handed over", "It is being handed over.", held)
	case hq.ActStarting:
		return starting
	case "restarting":
		return restarting
	}
	status := in.ComputerStatus()
	run := platform.ReadServiceStatus(status).Stands()
	if !live {
		//exhaustive:ignore — Other platform states leave the link to decide.
		switch run {
		case platform.RunStopped:
			if in.Link == hq.LinkKeyRefused {
				return waitingMate("stopped", "It is stopped and its key was refused.", restoreKey+" Then a person must start it on its page in Mate.")
			}
			return waitingMate("stopped", "It is stopped.", start)
		case platform.RunStopping:
			return waitingMate("being stopped", "It is being stopped.", start)
		case platform.RunStarting:
			return starting
		case platform.RunFailed:
			return waitingMate("its computer failed", "Its computer failed.", "A person can restart it on its page in Mate.")
		}
	}
	switch in.Link {
	case hq.LinkKeyRefused:
		return waitingMate("cannot connect because its key was refused", "It cannot connect because its key was refused.", restoreKey)
	case hq.LinkUpdate:
		return waitingMate("updating", "It is updating.", returning)
	case hq.LinkRestart:
		return restarting
	case hq.LinkNeedsUpdate:
		return mateStanding{"needs an update", "It needs an update.", "It needs an update, so it gets the message once it updates. Its answer comes back here then."}
	case hq.LinkUp:
		// During reconnect grace the link still reads up, but delivery can wait.
		state := "awake"
		switch {
		case !in.signedIn:
			state = "its owner not signed in"
		case in.Limit != nil:
			state += ", " + limitWords(in.Limit)
		}
		return mateStanding{state: state, advice: held}
	}
	if run == platform.RunChanging {
		return restarting
	}
	state := "not answering"
	if run == platform.RunRunning || status == "RUNNING" {
		state += ", though its computer runs"
	}
	return waitingMate(state, "It is not answering.", returning)
}

// An older HQ can require an update even while the computer is stopped.
func legacyReceiver(in mateStandingInput) mateStandingInput {
	switch in.delivery {
	case hq.DeliveryNow, hq.DeliveryOnSignIn:
		in.awake, in.receives = true, true
	case hq.DeliveryOnWake:
		in.receives = true
	}
	switch {
	case !in.receives:
		in.Link = hq.LinkNeedsUpdate
	case in.awake:
		in.Link = hq.LinkUp
	default:
		in.Link = hq.LinkDown
	}
	return in
}
