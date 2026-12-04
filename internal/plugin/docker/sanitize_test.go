package docker

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/hexane/atlas/internal/core/collect"
	"github.com/hexane/atlas/internal/platform/eventbus"
)

func TestSanitizeAttributesKeepsOnlyTheAllowlist(t *testing.T) {
	t.Parallel()

	attrs := map[string]string{
		"image":                                  "nginx:1.27",
		"name":                                   "web",
		"exitCode":                               "1",
		"com.docker.compose.project":             "shop",
		"com.docker.compose.service":             "api",
		"com.docker.compose.project.working_dir": "/srv/shop",
		"traefik.http.middlewares.auth.basicauth.users": "admin:$apr1$x",
		"signal": "15",
	}
	got := sanitizeAttributes(TopicContainerDied, attrs)
	want := map[string]string{"com.docker.compose.project": "shop", "com.docker.compose.service": "api", "signal": "15"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}

	if got := sanitizeAttributes(TopicImageChanged, map[string]string{"name": "nginx", "maintainer": "a@b.c"}); got != nil {
		t.Errorf("image attributes = %v, want none", got)
	}
	if got := sanitizeAttributes(TopicVolumeChanged, map[string]string{"driver": "local", "destination": "/data"}); len(got) != 1 || got["driver"] != "local" {
		t.Errorf("volume attributes = %v", got)
	}
}

func TestSanitizeAttributesTruncatesOnARuneBoundary(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("a", maxAttributeValueLen-1) + "é" + "tail"
	got := sanitizeAttributes(TopicContainerDied, map[string]string{"oldName": long})["oldName"]
	if len(got) != maxAttributeValueLen-1 || strings.ContainsRune(got, 'é') {
		t.Errorf("truncated to %d bytes: %q", len(got), got[len(got)-4:])
	}
}

func TestTrimActionDropsArguments(t *testing.T) {
	t.Parallel()

	for in, want := range map[string]string{
		"attach":           "attach",
		"top: ps aux":      "top",
		"update: --memory": "update",
	} {
		if got := trimAction(in); got != want {
			t.Errorf("trimAction(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSanitizePayloadDropsExecEventsFromOldAgents(t *testing.T) {
	t.Parallel()

	for _, action := range []string{
		"exec_create: /bin/sh -c pg_isready -U postgres",
		"exec_start: redis-cli -a s3cret ping",
		"exec_die",
	} {
		payload := mustJSON(t, map[string]any{
			"node_id": "n1", "container_id": "abc", "name": "db", "action": action,
			"attributes": map[string]string{"execID": "e1", "image": "postgres"},
		})
		if out, keep := SanitizePayload(string(TopicDaemonEvent), payload); keep || out != nil {
			t.Errorf("%q: keep = %v, out = %s", action, keep, out)
		}
	}
}

func TestSanitizePayloadCleansContainerEvents(t *testing.T) {
	t.Parallel()

	payload := mustJSON(t, map[string]any{
		"node_id": "n1", "container_id": "abc", "name": "web", "image": "nginx",
		"action": "die", "exit_code": "137", "at": "2026-12-04T10:00:00Z",
		"attributes": map[string]string{
			"traefik.http.middlewares.auth.basicauth.users": "admin:$apr1$x",
			"com.docker.compose.service":                    "web",
			"exitCode":                                      "137",
		},
	})
	out, keep := SanitizePayload(string(TopicContainerDied), payload)
	if !keep {
		t.Fatal("container event dropped")
	}
	if strings.Contains(string(out), "traefik") || strings.Contains(string(out), "apr1") {
		t.Errorf("label leaked: %s", out)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got["exit_code"] != "137" || got["name"] != "web" || got["action"] != "die" {
		t.Errorf("top-level fields changed: %s", out)
	}
	attrs, _ := got["attributes"].(map[string]any)
	if len(attrs) != 1 || attrs["com.docker.compose.service"] != "web" {
		t.Errorf("attributes = %v", attrs)
	}
}

func TestSanitizePayloadTrimsDaemonActionsAndDropsEmptyAttributes(t *testing.T) {
	t.Parallel()

	out, keep := SanitizePayload(string(TopicDaemonEvent), mustJSON(t, map[string]any{
		"action": "top: ps -ef", "attributes": map[string]string{"execID": "x"},
	}))
	if !keep {
		t.Fatal("dropped")
	}
	if string(out) != `{"action":"top"}` {
		t.Errorf("out = %s", out)
	}
}

func TestSanitizePayloadLeavesOtherTopicsAlone(t *testing.T) {
	t.Parallel()

	in := []byte(`{"action":"exec_create: x","attributes":{"k":"v"}}`)
	out, keep := SanitizePayload("system.boot", in)
	if !keep || string(out) != string(in) {
		t.Errorf("keep = %v, out = %s", keep, out)
	}
}

func TestSanitizePayloadReplacesUnreadableDockerPayloads(t *testing.T) {
	t.Parallel()

	out, keep := SanitizePayload(string(TopicContainerDied), []byte(`"not an object"`))
	if !keep || string(out) != "{}" {
		t.Errorf("keep = %v, out = %s", keep, out)
	}
}

func TestEventStreamerNeverPublishesExecEvents(t *testing.T) {
	t.Parallel()

	c := newFakeClient()
	bus := eventbus.New(eventbus.Options{BufferSize: 16})
	defer bus.Close()

	sub, err := bus.Subscribe("test", "docker.**")
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	out := make(chan collect.Sample, 8)
	st := newEventStreamer(c, bus, "node-1", nil)
	go func() { _ = st.Stream(ctx, out) }()

	c.events <- Event{Type: "container", Action: "exec_create: sh -c 'TOKEN=x curl ...'", ActorID: "abc", Time: time.Now()}
	c.events <- Event{
		Type: "container", Action: "rename", ActorID: "abc", ActorName: "web",
		Attributes: map[string]string{"oldName": "web-old", "secret.label": "x"}, Time: time.Now(),
	}

	select {
	case e := <-sub.C:
		payload, ok := e.Payload.(ContainerEvent)
		if !ok {
			t.Fatalf("payload type = %T", e.Payload)
		}
		if payload.Action != "rename" {
			t.Fatalf("first published event = %q, want the rename (exec must be dropped)", payload.Action)
		}
		if len(payload.Attributes) != 1 || payload.Attributes["oldName"] != "web-old" {
			t.Errorf("attributes = %v", payload.Attributes)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no event was published")
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
