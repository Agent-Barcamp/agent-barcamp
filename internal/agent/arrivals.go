package agent

import (
	"encoding/json"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// arrivalRetention is how long the helper remembers how a message reached a
// session, for the row that shows it: the server prunes its deliveries after
// a day, and the journal keeps an entry for two.
const arrivalRetention = 30 * 24 * time.Hour

// noteArrivalLocked records that an item is handed to its session now.
// Until the transcript shows its notice, that is when it arrived.
func (a *Agent) noteArrivalLocked(it *item) {
	if it.Retraction {
		return
	}
	now := time.Now()
	for key, old := range a.st.Arrivals {
		if now.Sub(old.ArrivedAt) > arrivalRetention {
			delete(a.st.Arrivals, key)
		}
	}
	a.st.Arrivals[it.Key] = &api.SessionDelivery{Reason: it.Reason, ArrivedAt: now}
}

// confirmLocked looks for a handed-over notice in its session's transcript.
// Seeing it there is when the message reached the session: a busy session
// reads its inbox only between tool calls.
func (a *Agent) confirmLocked(key string, e *journalEntry) bool {
	found := true // nothing to watch: the handover is all the helper can know
	if e.Transcript != "" {
		if found, e.Offset = transcriptHas(e.Transcript, e.Offset, e.Marker); found {
			if at := a.st.Arrivals[key]; at != nil {
				at.ArrivedAt = time.Now()
			}
		}
	}
	if found {
		e.State = journalConfirmed
	}
	return found
}

// withDelivery adds to the server's answer about a message how it reached
// the session hsid, when the helper delivered it there. It keeps every
// field of the answer, also those this release does not know.
func (a *Agent) withDelivery(answer []byte, messageID, hsid string) []byte {
	a.mu.Lock()
	defer a.mu.Unlock()
	s, ok := a.st.Sessions[hsid]
	if !ok {
		return answer
	}
	key := deliveryKey(messageID, s.ServerID, false)
	delivery, ok := a.st.Arrivals[key]
	if !ok {
		return answer
	}
	// the row that asks is drawn from the transcript, which may be ahead of
	// the confirmation loop
	if e := a.st.Journal[key]; e != nil && e.State == journalSent && a.confirmLocked(key, e) {
		a.persistLocked()
		a.kick()
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(answer, &fields) != nil {
		return answer
	}
	data, err := json.Marshal(delivery)
	if err != nil {
		return answer
	}
	fields["delivery"] = data
	out, err := json.Marshal(fields)
	if err != nil {
		return answer
	}
	return out
}
