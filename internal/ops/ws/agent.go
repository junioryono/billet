package ws

import (
	"strconv"

	"github.com/junioryono/billet/internal/api/apiwire"
)

// describeAgent is a workspace's agent's state as `billet ws show` says it (#1324): the
// guest's word, said to be its, in words of billet's own for every value of the closed
// sets, and anything outside them quoted, never printed bare.
func describeAgent(a apiwire.AgentState) string {
	if a.Read != apiwire.AgentRead {
		return "unknown: " + agentWhyWords(a.Why)
	}

	state := agentStateWords(a.State)

	// A RESTARTING AGENT'S FINISHED IS THE ONE THAT ENDED, never the one started again (#1391); and
	// none is no finish it reported, whatever else it last did.
	switch {
	case a.Session == "restarting" && a.State == "finished":
		state = "the agent that ended had finished responding before it ended"
	case a.Session == "restarting" && a.State == "none":
		state = "the agent that ended had not reported finishing"
	}

	words := agentSessionWords(a) + "; " + state

	// THE LAST START ITS OWNER ASKED (#1462), and what became of it.
	if a.StartRequest != "" {
		words += "; its last start asked " + startOutcomeWords(a.StartOutcome)
	}

	if a.Event != "" || a.At != "" {
		words += " ("

		if a.Event != "" {
			words += "hook " + strconv.Quote(a.Event)
		}

		if a.At != "" {
			if a.Event != "" {
				words += " "
			}

			words += "at " + strconv.Quote(a.At) + " by its clock"
		}

		words += ")"
	}

	return words + ", as its guest reports it"
}

func agentWhyWords(why string) string {
	switch why {
	case apiwire.AgentWhyNotOffered:
		return "this control plane serves no node wire to ask its guest through"
	case apiwire.AgentWhyNodeTooOld:
		return "its node's billet does not ask an agent's state; an operator upgrades the node"
	case apiwire.AgentWhyNoService:
		return "its guest serves no agent state: it is still starting, or its golden predates the service and is " +
			"rebuilt"
	case apiwire.AgentWhyStarting:
		return "its guest is still starting"
	case apiwire.AgentWhyUnreachable:
		return "its node or its guest could not be reached just now"
	case apiwire.AgentWhyUnreadable:
		return "its guest's answer could not be read"
	case apiwire.AgentWhyBusy:
		return "the control plane is asking as many guests as it asks at once; ask again"
	default:
		return "the control plane could not say (" + strconv.Quote(why) + ")"
	}
}

// agentSessionWords is a's session in words: for an agent its guest's supervisor saw end
// (#1391), how it ended and what becomes of it.
func agentSessionWords(a apiwire.AgentState) string {
	switch a.Session {
	case "up":
		if a.Restarts > 0 {
			return "its session is up (started again " + strconv.Itoa(a.Restarts) + " times in a row after it " +
				"ended unexpectedly)"
		}

		return "its session is up"
	case "down":
		return "no session of it is running"
	case "unknown":
		return "whether its session is up could not be told"
	case "restarting":
		return "it " + agentExitWords(a.Exit) + " and is being started again on its conversation (restart " +
			strconv.Itoa(a.Restarts) + " of 5)"
	case "exited":
		words := "it " + agentExitWords(a.Exit) + " and is not started again"
		if a.Exit == "crashed" || a.Exit == "unknown" {
			words += " (it was started again " + strconv.Itoa(a.Restarts) + " times in a row)"
		}

		return words + "; `billet ws agent start <workspace>` starts it again on its conversation"
	default:
		return "its session is " + strconv.Quote(a.Session)
	}
}

// startOutcomeWords is what became of the last start its owner asked, in words.
func startOutcomeWords(outcome string) string {
	switch outcome {
	case "starting":
		return "is still being carried out"
	case "started":
		return "started it"
	case "ended":
		return "ended as it started"
	case "not_started":
		return "started nothing"
	case "unknown":
		return "could not be told"
	default:
		return "says " + strconv.Quote(outcome)
	}
}

// agentExitWords is how an agent ended, in words.
func agentExitWords(exit string) string {
	switch exit {
	case "deliberate":
		return "exited by its own choice (its owner's /exit, for one)"
	case "stopped":
		return "was stopped"
	case "crashed":
		return "ended unexpectedly"
	case "unknown":
		return "ended in a way its guest could not tell"
	default:
		return "ended (" + strconv.Quote(exit) + ")"
	}
}

func agentStateWords(state string) string {
	switch state {
	case "none":
		return "no record of its hooks is present"
	case "working":
		return "working"
	case "waiting":
		return "waiting for you"
	case "finished":
		return "finished responding"
	case "unknown":
		return "its hooks' record could not be read"
	default:
		return "its hooks say " + strconv.Quote(state)
	}
}
