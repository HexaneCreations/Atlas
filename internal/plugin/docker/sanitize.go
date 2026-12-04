package docker

import (
	"bytes"
	"encoding/json"
	"strings"
	"unicode/utf8"

	"github.com/hexane/atlas/internal/platform/eventbus"
)

// maxAttributeValueLen caps an allowlisted attribute value, in bytes.
const maxAttributeValueLen = 256

// allowedAttributes is the complete set of daemon actor attributes that may
// be stored, per topic. Docker copies every container and image label into
// an event's attributes, and labels routinely hold host paths, proxy
// credentials and tokens, so anything not named here is dropped.
var allowedAttributes = map[eventbus.Topic]map[string]bool{
	TopicContainerStarted:   containerAttributes,
	TopicContainerStopped:   containerAttributes,
	TopicContainerDied:      containerAttributes,
	TopicContainerOOM:       containerAttributes,
	TopicContainerHealth:    containerAttributes,
	TopicContainerCreated:   containerAttributes,
	TopicContainerDestroyed: containerAttributes,
	TopicDaemonEvent:        containerAttributes,
	TopicVolumeChanged:      {"driver": true},
	TopicNetworkChanged:     {"type": true},
}

var containerAttributes = map[string]bool{
	"com.docker.compose.project": true,
	"com.docker.compose.service": true,
	"signal":                     true,
	"oldName":                    true,
}

// isExecAction reports whether action belongs to a container exec. Docker
// writes the full command line into the action ("exec_create: sh -c ..."),
// so these events are never published or stored.
func isExecAction(action string) bool { return strings.HasPrefix(action, "exec_") }

// trimAction keeps only the action name of an uncategorised daemon event,
// dropping any argument Docker appended after a colon.
func trimAction(action string) string {
	name, _, _ := strings.Cut(action, ":")
	return strings.TrimSpace(name)
}

// sanitizeAttributes returns the allowlisted subset of attrs for topic, or
// nil when nothing survives.
func sanitizeAttributes(topic eventbus.Topic, attrs map[string]string) map[string]string {
	allowed := allowedAttributes[topic]
	var out map[string]string
	for k, v := range attrs {
		if !allowed[k] {
			continue
		}
		if out == nil {
			out = make(map[string]string, len(allowed))
		}
		out[k] = truncate(v)
	}
	return out
}

func truncate(v string) string {
	if len(v) <= maxAttributeValueLen {
		return v
	}
	cut := maxAttributeValueLen
	for cut > 0 && !utf8.RuneStart(v[cut]) {
		cut--
	}
	return v[:cut]
}

// SanitizePayload applies the event rules to a stored or forwarded Docker
// event payload: exec events are dropped (keep false), uncategorised daemon
// actions lose their arguments, and attributes are reduced to the
// allowlist. Topics outside the plugin are returned unchanged. It exists for
// the control plane, which must also clean events from agents that predate
// these rules.
func SanitizePayload(topic string, payload []byte) (out []byte, keep bool) {
	t := eventbus.Topic(topic)
	if !strings.HasPrefix(topic, "docker.") {
		return payload, true
	}

	var fields map[string]any
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.UseNumber()
	if err := dec.Decode(&fields); err != nil || fields == nil {
		// Not the shape this plugin publishes: store nothing that could
		// carry what the allowlist exists to remove.
		return []byte("{}"), true
	}

	if action, ok := fields["action"].(string); ok {
		if isExecAction(action) {
			return nil, false
		}
		if t == TopicDaemonEvent {
			fields["action"] = trimAction(action)
		}
	}

	if raw, ok := fields["attributes"].(map[string]any); ok {
		attrs := make(map[string]string, len(raw))
		for k, v := range raw {
			if s, isString := v.(string); isString {
				attrs[k] = s
			}
		}
		if clean := sanitizeAttributes(t, attrs); clean != nil {
			fields["attributes"] = clean
		} else {
			delete(fields, "attributes")
		}
	}

	out, err := json.Marshal(fields)
	if err != nil {
		return []byte("{}"), true
	}
	return out, true
}
