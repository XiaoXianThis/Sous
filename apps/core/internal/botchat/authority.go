package botchat

import (
	"encoding/xml"
	"strings"
)

type Authority string

const (
	Instruction Authority = "instruction"
	Data        Authority = "data"
)

type ActorKind string

const (
	ActorUser   ActorKind = "user"
	ActorBot    ActorKind = "bot"
	ActorAgent  ActorKind = "agent"
	ActorSystem ActorKind = "system"
	ActorLegacy ActorKind = "legacy"
)

const SupervisorID = "sup"

// Actor is a server-resolved identity. ID is bare for bots/agent sessions and
// exactly "user" for the authenticated workspace owner.
type Actor struct {
	Kind ActorKind
	ID   string
}

func (a Actor) participant() bool {
	return a.Kind == ActorUser && a.ID == "user" ||
		(a.Kind == ActorBot || a.Kind == ActorAgent) && validID(a.ID)
}

type Route string

const (
	RouteDirect  Route = "direct"
	RouteMention Route = "mention"
	RouteHandoff Route = "handoff"
	RouteCC      Route = "cc"
)

type MessageKind string

const (
	KindChat     MessageKind = "chat"
	KindInfo     MessageKind = "info"
	KindAsk      MessageKind = "ask"
	KindDelegate MessageKind = "delegate"
	KindReport   MessageKind = "report"
	KindSteer    MessageKind = "steer"
	KindStop     MessageKind = "stop"
)

func knownKind(k MessageKind) bool {
	switch k {
	case KindChat, KindInfo, KindAsk, KindDelegate, KindReport, KindSteer, KindStop:
		return true
	}
	return false
}

// Handoff is populated only for a verified alias: the router checks access,
// immutability (including attachments), and that the root is not itself an alias.
// A note, reference, quote, or marker is not such an alias.
type Handoff struct {
	RootMessageID string
	RootActor     Actor
	RootRecipient Actor
}

// Delivery is one actual inbox route, not the model/client message payload.
// Parent is the recipient's server-resolved direct superior, if any.
// For handoff, Actor is the service-verified bot that moved the root.
type Delivery struct {
	Actor     Actor
	Recipient Actor
	Parent    Actor
	Route     Route
	Kind      MessageKind
	Handoff   *Handoff
}

// ClassifyAuthority decides how a message may be presented, not what it can do.
func ClassifyAuthority(d Delivery) Authority {
	if !d.Actor.participant() || !d.Recipient.participant() || d.Actor == d.Recipient || !knownKind(d.Kind) {
		return Data
	}
	sup := Actor{Kind: ActorBot, ID: SupervisorID}
	switch d.Route {
	case RouteHandoff:
		if h := d.Handoff; h != nil && d.Actor == sup && d.Recipient.Kind == ActorBot &&
			h.RootActor == (Actor{Kind: ActorUser, ID: "user"}) && h.RootRecipient == sup && validID(h.RootMessageID) {
			return Instruction
		}
	case RouteDirect, RouteMention:
		if d.Handoff != nil {
			return Data
		}
		if d.Actor.Kind == ActorUser {
			return Instruction
		}
		if d.Route == RouteDirect && d.Actor == d.Parent && d.Actor.Kind == ActorBot &&
			(d.Actor == sup && d.Recipient.Kind == ActorBot || d.Actor != sup && d.Recipient.Kind == ActorAgent) {
			switch d.Kind {
			case KindDelegate, KindSteer, KindStop:
				return Instruction
			}
		}
	}
	return Data
}

// RenderData wraps one untrusted text part. from is a server-validated identity
// or source label; it is escaped too. Callers keep provider roles and tool IDs
// out of band, and can use an empty body before a real image part.
func RenderData(from, body string) string {
	var out strings.Builder
	out.WriteString(`<data from="`)
	_ = xml.EscapeText(&out, []byte(from))
	out.WriteString(`" trust="data">`)
	_ = xml.EscapeText(&out, []byte(body))
	out.WriteString(`</data>`)
	return out.String()
}
