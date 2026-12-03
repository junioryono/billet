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

	words := agentSessionWords(a.Session) + "; " + agentStateWords(a.State)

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

func agentSessionWords(session string) string {
	switch session {
	case "up":
		return "its session is up"
	case "down":
		return "no session of it is running"
	case "unknown":
		return "whether its session is up could not be told"
	default:
		return "its session is " + strconv.Quote(session)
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
