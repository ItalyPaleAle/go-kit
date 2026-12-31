package siem

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net/netip"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// maxReducedFieldLength is the maximum length, in bytes, of the identifiers kept in an event that is shipped without its free-form fields
const maxReducedFieldLength = 256

// emptyMetadata is the value used when an event carries no metadata
var emptyMetadata = json.RawMessage(`{}`)

// Event is a single audit event in the SIEM wire format.
type Event struct {
	SchemaVersion int       `json:"schemaVersion"`
	Source        string    `json:"source"`
	InstanceID    string    `json:"instanceId"`
	ID            string    `json:"id"`
	Time          time.Time `json:"time"`
	EventType     string    `json:"eventType"`
	Outcome       string    `json:"outcome"`
	AuthMethod    string    `json:"authMethod"`
	ActorUserID   string    `json:"actorUserId,omitempty"`
	TargetUserID  string    `json:"targetUserId,omitempty"`
	HTTPRequestID string    `json:"httpRequestId,omitempty"`
	ClientIP      string    `json:"clientIp,omitempty"`
	UserAgent     string    `json:"userAgent,omitempty"`

	// Attributes carries the application's own correlation identifiers
	// Entries with an empty value are dropped
	Attributes map[string]string `json:"attributes,omitempty"`

	// Metadata is the event's own free-form payload, passed through verbatim as a JSON object
	// This is always present, and "{}" when the event carries none
	Metadata json.RawMessage `json:"metadata"`

	// Reduced is true when the collector rejected the complete event, so this one was sent in its place without the free-form fields
	// This is set by the shipper, and a Store must leave it unset
	Reduced bool `json:"reduced,omitempty"`

	// Position is where this event sits in the shipping order
	// This is internal and not part of the encoded data
	Position Position `json:"-"`
}

// envelope is the body sent when the format is FormatJSON
type envelope struct {
	SchemaVersion int       `json:"schemaVersion"`
	Source        string    `json:"source"`
	InstanceID    string    `json:"instanceId"`
	SentAt        time.Time `json:"sentAt"`
	Count         int       `json:"count"`
	Events        []Event   `json:"events"`
}

// stamp fills in the fields the Store does not populate and normalizes the ones that must always be present
func (e *Event) stamp(source string, instanceID string) {
	e.SchemaVersion = SchemaVersion
	e.Source = source
	e.InstanceID = instanceID

	// created_at is stored as Unix seconds, so the timestamp has second precision
	e.Time = e.Time.UTC()

	// An attribute with no value is the application saying the column was NULL, so drop it rather than emitting an empty string
	// Work on a clone
	hasEmptyAttr := false
	for _, v := range e.Attributes {
		if v == "" {
			hasEmptyAttr = true
			break
		}
	}
	if hasEmptyAttr {
		cloned := maps.Clone(e.Attributes)
		for k, v := range cloned {
			if v == "" {
				delete(cloned, k)
			}
		}
		e.Attributes = cloned
	}

	// Metadata is passed through verbatim as a JSON object
	// Non-object values (such as null, arrays, or scalars) fall back to "{}" so collectors expecting an object do not reject the batch
	trimmed := bytes.TrimSpace(e.Metadata)
	if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(trimmed) {
		e.Metadata = emptyMetadata
	}
}

// withoutFreeFormFields returns a copy of the event that a collector can be expected to accept whatever the original contained
// It drops the fields a client can fill with content of its choice, and keeps what identifies the event and the parties involved
func (e *Event) withoutFreeFormFields() Event {
	reduced := Event{
		ID:           e.ID,
		Time:         e.Time,
		EventType:    e.EventType,
		Outcome:      e.Outcome,
		AuthMethod:   e.AuthMethod,
		ActorUserID:  sanitizeIdentifier(e.ActorUserID),
		TargetUserID: sanitizeIdentifier(e.TargetUserID),
		Reduced:      true,
		Position:     e.Position,
	}

	// The address can come from a header, so keep it only if it's valid, and without the zone, which can be any string
	addr, err := netip.ParseAddr(e.ClientIP)
	if err == nil {
		reduced.ClientIP = addr.WithZone("").String()
	}

	return reduced
}

// sanitizeIdentifier removes the characters that are not printable from an identifier and limits its length
// Identifiers normally come from the application, but they can also be what a client typed in, such as the user name in a failed login
func sanitizeIdentifier(val string) string {
	val = strings.Map(func(r rune) rune {
		if r == utf8.RuneError || !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, val)

	if len(val) <= maxReducedFieldLength {
		return val
	}

	// Do not cut a character in half
	end := maxReducedFieldLength
	for !utf8.RuneStart(val[end]) {
		end--
	}
	return val[:end]
}

// encodeBatch renders the events in the given format and returns the body along with its content type
func encodeBatch(events []Event, format Format, source string, instanceID string, now time.Time) (body []byte, contentType string, err error) {
	// All events are stamped in place
	for i := range events {
		events[i].stamp(source, instanceID)
	}

	buf := &bytes.Buffer{}
	enc := json.NewEncoder(buf)
	enc.SetEscapeHTML(false)

	switch format {
	case FormatJSON:
		err = enc.Encode(envelope{
			SchemaVersion: SchemaVersion,
			Source:        source,
			InstanceID:    instanceID,
			SentAt:        now.UTC(),
			Count:         len(events),
			Events:        events,
		})
		if err != nil {
			return nil, "", fmt.Errorf("failed to encode batch envelope: %w", err)
		}
	default:
		// Encode terminates every line with a newline, including the last one
		for i := range events {
			err = enc.Encode(events[i])
			if err != nil {
				return nil, "", fmt.Errorf("failed to encode event %q: %w", events[i].ID, err)
			}
		}
	}

	return buf.Bytes(), format.contentType(), nil
}
