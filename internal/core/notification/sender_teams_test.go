package notification

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// allowTestServerHost temporarily allowlists host (an httptest server's
// 127.0.0.1) so a test can exercise TeamsSender.Send end to end, including
// its own TeamsSecret.Validate call, against a local fixture server — a
// real Workflows host is never reachable from a test.
//
// Mutates the package-level TeamsAllowedHostSuffixes, so the calling test
// must not call t.Parallel(): every test in this package that only reads
// it (config_test.go's TeamsSecret tests included) does, and parallel
// tests never run concurrently with a non-parallel one, only with each
// other — so this stays race-free as long as callers stay sequential.
func allowTestServerHost(t *testing.T, host string) {
	t.Helper()
	orig := TeamsAllowedHostSuffixes
	TeamsAllowedHostSuffixes = append(append([]string{}, orig...), host)
	t.Cleanup(func() { TeamsAllowedHostSuffixes = orig })
}

// teamsSecretJSON builds the sealed-secret JSON a "teams" channel's
// decrypted secret_ciphertext decodes to.
func teamsSecretJSON(url string) string {
	return fmt.Sprintf(`{"url":%q}`, url)
}

// TestTeamsSenderPayloadShape is a snapshot test of the envelope and
// Adaptive Card shape the brief specifies: {"type":"message","attachments":
// [{"contentType":"application/vnd.microsoft.card.adaptive","contentUrl":
// null,"content": <card>}]}, with the card showing severity, node and
// subject as facts and the delivery's title/message as its body.
func TestTeamsSenderPayloadShape(t *testing.T) {
	// Not t.Parallel(): mutates TeamsAllowedHostSuffixes, see
	// allowTestServerHost.
	var captured map[string]any
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ct := r.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", ct)
		}
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	allowTestServerHost(t, "127.0.0.1")

	// srv.Client() trusts the fixture server's self-signed certificate,
	// which a real Workflows destination would never present; this test
	// is about the payload shape and the real TeamsSecret.Validate path
	// (via the temporary host allowlist entry above), not certificate
	// trust, which the guarded client's own tests already cover.
	sender := &TeamsSender{client: srv.Client()}
	channel := Channel{Type: ChannelTeams, Config: map[string]any{}}
	d := Delivery{
		EventID: "evt-1", Kind: KindFiring, Trigger: TriggerDiskPct, NodeID: "node-7", Subject: "/var",
		Severity: SeverityCritical, Title: "disk_pct critical on node-7", Message: "disk usage is 95% on /var",
	}

	if err := sender.Send(context.Background(), channel, teamsSecretJSON(srv.URL), d); err != nil {
		t.Fatalf("Send: %v", err)
	}

	if captured["type"] != "message" {
		t.Errorf("type = %v, want \"message\"", captured["type"])
	}
	attachments, ok := captured["attachments"].([]any)
	if !ok || len(attachments) != 1 {
		t.Fatalf("attachments = %v, want exactly one", captured["attachments"])
	}
	attachment, ok := attachments[0].(map[string]any)
	if !ok {
		t.Fatalf("attachment is not an object: %v", attachments[0])
	}
	if attachment["contentType"] != "application/vnd.microsoft.card.adaptive" {
		t.Errorf("contentType = %v, want the adaptive card content type", attachment["contentType"])
	}
	if _, isNull := attachment["contentUrl"]; !isNull || attachment["contentUrl"] != nil {
		t.Errorf("contentUrl = %v, want null", attachment["contentUrl"])
	}
	content, ok := attachment["content"].(map[string]any)
	if !ok {
		t.Fatalf("content is not an object: %v", attachment["content"])
	}
	if content["type"] != "AdaptiveCard" {
		t.Errorf("content.type = %v, want AdaptiveCard", content["type"])
	}

	body, ok := content["body"].([]any)
	if !ok || len(body) < 2 {
		t.Fatalf("content.body = %v, want at least a heading and a FactSet", content["body"])
	}
	var factSet map[string]any
	for _, block := range body {
		b, ok := block.(map[string]any)
		if ok && b["type"] == "FactSet" {
			factSet = b
		}
	}
	if factSet == nil {
		t.Fatal("no FactSet block found in the card body")
	}
	facts, ok := factSet["facts"].([]any)
	if !ok {
		t.Fatalf("facts = %v, want a list", factSet["facts"])
	}
	want := map[string]string{"Severity": "critical", "Node": "node-7", "Subject": "/var"}
	got := map[string]string{}
	for _, f := range facts {
		fact, ok := f.(map[string]any)
		if !ok {
			continue
		}
		title, _ := fact["title"].(string)
		value, _ := fact["value"].(string)
		got[title] = value
	}
	for title, wantValue := range want {
		if got[title] != wantValue {
			t.Errorf("fact %q = %q, want %q (facts: %v)", title, got[title], wantValue, got)
		}
	}

	bodyText := joinTextBlocks(body)
	if !strings.Contains(bodyText, "Disk usage high: /var on node-7") || !strings.Contains(bodyText, d.Message) {
		t.Errorf("card body text %q does not contain both the plain-language title and the message", bodyText)
	}
	for _, f := range facts {
		if fact, _ := f.(map[string]any); fact["title"] == "Trigger" {
			t.Errorf("card still has a Trigger row: %v", facts)
		}
	}
}

func joinTextBlocks(body []any) string {
	var out string
	for _, block := range body {
		b, ok := block.(map[string]any)
		if !ok || b["type"] != "TextBlock" {
			continue
		}
		if text, ok := b["text"].(string); ok {
			out += text + "\n"
		}
	}
	return out
}

// TestTeamsSenderRejectsDisallowedHost proves the host allowlist is
// enforced at send time, not just by whatever created the channel.
func TestTeamsSenderRejectsDisallowedHost(t *testing.T) {
	t.Parallel()
	sender := NewTeamsSender()
	channel := Channel{Type: ChannelTeams, Config: map[string]any{}}
	err := sender.Send(context.Background(), channel, teamsSecretJSON("https://evil.example.com/webhook"), Delivery{Title: "t", Message: "m"})
	if err == nil {
		t.Fatal("expected a disallowed host to be rejected")
	}
}

// TestTeamsSenderTreatsRedirectAsFailure proves a 3xx response from the
// destination is reported as a failed delivery, not a success.
func TestTeamsSenderTreatsRedirectAsFailure(t *testing.T) {
	// Not t.Parallel(): mutates TeamsAllowedHostSuffixes, see
	// allowTestServerHost.
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://logic.azure.com/elsewhere", http.StatusFound)
	}))
	defer srv.Close()
	allowTestServerHost(t, "127.0.0.1")

	// srv.Client() trusts the fixture's certificate but follows redirects
	// by default; production's guarded client never does (see
	// httpclient_test.go), so this test matches that by overriding
	// CheckRedirect — otherwise it would try to actually dial
	// logic.azure.com.
	client := srv.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	sender := &TeamsSender{client: client}
	channel := Channel{Type: ChannelTeams, Config: map[string]any{}}
	err := sender.Send(context.Background(), channel, teamsSecretJSON(srv.URL), Delivery{Title: "t", Message: "m"})
	if err == nil {
		t.Fatal("expected a redirect response to be treated as a failed delivery")
	}
}

// TestTeamsSenderNeverPutsTheURLInAnError proves item 2: a destination
// error carries the operation and the host, never the full URL — a real
// Workflows sig= would otherwise leak through a dial failure's error text.
// The SSRF guard's own refusal of loopback (deterministic, no real
// network dependency, see httpclient_test.go) is the dial failure used
// here; wrapSendError must scrub it the same as any other.
func TestTeamsSenderNeverPutsTheURLInAnError(t *testing.T) {
	// Not t.Parallel(): mutates TeamsAllowedHostSuffixes, see
	// allowTestServerHost.
	allowTestServerHost(t, "127.0.0.1")
	sender := NewTeamsSender()
	channel := Channel{Type: ChannelTeams, Config: map[string]any{}}
	const sig = "qT3x9f0ZkY8n2hY4ndaBcde-S0meRealLookingSignature123"
	secret := teamsSecretJSON("https://127.0.0.1:1/workflows/abcd1234/triggers/manual/paths/invoke?sig=" + sig)

	err := sender.Send(context.Background(), channel, secret, Delivery{Title: "t", Message: "m"})
	if err == nil {
		t.Fatal("expected the destination to fail (loopback is refused by the SSRF guard before any real dial)")
	}
	if strings.Contains(err.Error(), sig) || strings.Contains(err.Error(), "workflows/abcd1234") {
		t.Errorf("error leaked the url: %v", err)
	}
}

func cardJSON(t *testing.T, d Delivery) string {
	t.Helper()
	b, err := json.MarshalIndent(adaptiveCard(d), "", "  ")
	if err != nil {
		t.Fatalf("marshal card: %v", err)
	}
	return string(b)
}

func containerExitDelivery() Delivery {
	return Delivery{
		EventID: "evt-1", Kind: KindFiring, Trigger: TriggerContainerExit,
		NodeID: "b53fd026994b1bf7c0ffee0123456789", NodeName: "web-01", NodeAddress: "203.0.113.7",
		Subject: "atlas-alert-test", Severity: SeverityCritical, Title: "Container exited",
		Details:   MonitorDetails{ExitCode: ptrInt(137)},
		Message:   "container atlas-alert-test exited with code 137 (killed or out of memory)",
		CreatedAt: time.Date(2026, 11, 26, 9, 41, 7, 0, time.FixedZone("IST", 5*3600+1800)),
	}
}

func TestAdaptiveCardFiringContainerExitGolden(t *testing.T) {
	t.Parallel()
	want := `{
  "$schema": "http://adaptivecards.io/schemas/adaptive-card.json",
  "body": [
    {
      "color": "Attention",
      "size": "Medium",
      "text": "Container stopped: atlas-alert-test",
      "type": "TextBlock",
      "weight": "Bolder",
      "wrap": true
    },
    {
      "isSubtle": true,
      "spacing": "None",
      "text": "Fired {{DATE(2026-11-26T04:11:07Z, SHORT)}} at {{TIME(2026-11-26T04:11:07Z)}}",
      "type": "TextBlock",
      "wrap": true
    },
    {
      "facts": [
        {
          "title": "Severity",
          "value": "critical"
        },
        {
          "title": "Node",
          "value": "web-01"
        },
        {
          "title": "Address",
          "value": "203.0.113.7"
        },
        {
          "title": "Subject",
          "value": "atlas-alert-test"
        },
        {
          "title": "Exit code",
          "value": "137 (killed or out of memory)"
        }
      ],
      "type": "FactSet"
    },
    {
      "text": "container atlas-alert-test exited with code 137 (killed or out of memory)",
      "type": "TextBlock",
      "wrap": true
    }
  ],
  "fallbackText": "Container stopped: atlas-alert-test\ncontainer atlas-alert-test exited with code 137 (killed or out of memory)\n2026-11-26 04:11 UTC",
  "type": "AdaptiveCard",
  "version": "1.4"
}`
	if got := cardJSON(t, containerExitDelivery()); got != want {
		t.Errorf("card =\n%s\nwant\n%s", got, want)
	}
}

func TestAdaptiveCardTestNotificationGolden(t *testing.T) {
	t.Parallel()
	n := testNotification("ops")
	d := Delivery{EventID: n.EventID, Kind: n.Kind, ChannelType: ChannelTeams, Title: n.Title, Message: n.Message,
		CreatedAt: time.Date(2026, 11, 26, 4, 11, 0, 0, time.UTC)}
	want := `{
  "$schema": "http://adaptivecards.io/schemas/adaptive-card.json",
  "body": [
    {
      "size": "Medium",
      "text": "Atlas test notification",
      "type": "TextBlock",
      "weight": "Bolder",
      "wrap": true
    },
    {
      "isSubtle": true,
      "spacing": "None",
      "text": "Sent {{DATE(2026-11-26T04:11:00Z, SHORT)}} at {{TIME(2026-11-26T04:11:00Z)}}",
      "type": "TextBlock",
      "wrap": true
    },
    {
      "text": "This is a test of the \"ops\" notification channel.",
      "type": "TextBlock",
      "wrap": true
    }
  ],
  "fallbackText": "Atlas test notification\nThis is a test of the \"ops\" notification channel.\n2026-11-26 04:11 UTC",
  "type": "AdaptiveCard",
  "version": "1.4"
}`
	if got := cardJSON(t, d); got != want {
		t.Errorf("card =\n%s\nwant\n%s", got, want)
	}

	// A test card never has a FactSet, never empty rows.
	if got := cardJSON(t, d); strings.Contains(got, "FactSet") {
		t.Errorf("a card with no facts still has a FactSet:\n%s", got)
	}
}

func cardFacts(t *testing.T, d Delivery) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, block := range adaptiveCard(d)["body"].([]map[string]any) {
		if block["type"] != "FactSet" {
			continue
		}
		for _, f := range block["facts"].([]map[string]any) {
			title, value := f["title"].(string), f["value"].(string)
			if value == "" {
				t.Errorf("fact %q has an empty value", title)
			}
			out[title] = value
		}
	}
	return out
}

func TestAdaptiveCardNodeFallbackAndOptionalFacts(t *testing.T) {
	t.Parallel()
	d := containerExitDelivery()
	d.NodeName, d.NodeAddress, d.Subject = "", "", ""
	facts := cardFacts(t, d)
	if facts["Node"] != d.NodeID {
		t.Errorf("Node = %q, want the full id %q when no name is known", facts["Node"], d.NodeID)
	}
	for _, absent := range []string{"Address", "Subject"} {
		if _, ok := facts[absent]; ok {
			t.Errorf("fact %q present with no value", absent)
		}
	}

	d.NodeName = "db"
	if got := cardFacts(t, d)["Node"]; got != "db" {
		t.Errorf("Node = %q, want the name only", got)
	}
	d.NodeAddress = "198.51.100.4"
	if got := cardFacts(t, d)["Address"]; got != "198.51.100.4" {
		t.Errorf("Address = %q", got)
	}
}

func TestAdaptiveCardTitleAndColourFollowKind(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		kind      Kind
		severity  Severity
		wantTitle string
		wantColor any
	}{
		{KindFiring, SeverityCritical, "Container stopped: atlas-alert-test", "Attention"},
		{KindFiring, SeverityWarning, "Container stopped: atlas-alert-test", "Warning"},
		{KindEscalated, SeverityCritical, "Escalated: Container stopped: atlas-alert-test", "Attention"},
		{KindRecovered, SeverityCritical, "Recovered: atlas-alert-test is running again", "Good"},
		{KindFlapping, SeverityCritical, "Flapping: Container stopped: atlas-alert-test", nil},
		{KindTest, "", "Container exited", nil},
	} {
		d := containerExitDelivery()
		d.Kind, d.Severity = tc.kind, tc.severity
		title := adaptiveCard(d)["body"].([]map[string]any)[0]
		if title["text"] != tc.wantTitle || title["color"] != tc.wantColor {
			t.Errorf("%s/%s: title %q colour %v, want %q colour %v",
				tc.kind, tc.severity, title["text"], title["color"], tc.wantTitle, tc.wantColor)
		}
	}
}

func TestAdaptiveCardTitlesForEveryTrigger(t *testing.T) {
	t.Parallel()
	node := Delivery{NodeID: "n1", NodeName: "web-01"}
	mon := Delivery{MonitorID: "m1", MonitorName: "Shop"}
	for _, tc := range []struct {
		base          Delivery
		trigger       Trigger
		subject       string
		firing, recov string
	}{
		{node, TriggerNodeDown, "", "Node unreachable: web-01", "Recovered: web-01 is reporting again"},
		{node, TriggerDiskPct, "/var", "Disk usage high: /var on web-01", "Recovered: /var on web-01 is back below the threshold"},
		{node, TriggerRAMPct, "", "Memory usage high: web-01", "Recovered: web-01 memory is back below the threshold"},
		{node, TriggerContainerExit, "api", "Container stopped: api", "Recovered: api is running again"},
		{node, TriggerContainerRestart, "api", "Container restarting: api", "Recovered: api has stopped restarting"},
		{node, TriggerServiceFailed, "nginx.service", "Service down: nginx.service", "Recovered: nginx.service is running again"},
		{mon, TriggerWebsiteDown, "", "Website down: Shop", "Recovered: Shop is up again"},
		{mon, TriggerWebsiteCertExpiry, "", "Certificate expiring: Shop", "Recovered: Shop has a renewed certificate"},
		{mon, TriggerDatabaseDown, "", "Database down: Shop", "Recovered: Shop is reachable again"},
		// No subject name: the delivery's own title.
		{node, TriggerContainerExit, "", "Container exited", "Recovered: Container exited"},
	} {
		d := tc.base
		d.Trigger, d.Subject, d.Title, d.Kind = tc.trigger, tc.subject, "Container exited", KindFiring
		if got := cardTitle(d); got != tc.firing {
			t.Errorf("%s firing title = %q, want %q", tc.trigger, got, tc.firing)
		}
		d.Kind = KindRecovered
		if got := cardTitle(d); got != tc.recov {
			t.Errorf("%s recovered title = %q, want %q", tc.trigger, got, tc.recov)
		}
	}
}

func TestAdaptiveCardRecoveredShowsResolvedAndDuration(t *testing.T) {
	t.Parallel()
	d := containerExitDelivery()
	d.Kind, d.Details = KindRecovered, MonitorDetails{OutageSeconds: ptrInt(5*3600 + 29*60 + 12)}
	facts := cardFacts(t, d)
	if facts["Status"] != "Resolved" || facts["Down for"] != "5h 29m" {
		t.Errorf("facts = %v, want Status Resolved and Down for 5h 29m", facts)
	}
	if _, ok := facts["Severity"]; ok {
		t.Errorf("a recovered card still shows the original severity: %v", facts)
	}
	if _, ok := facts["Exit code"]; ok {
		t.Errorf("a recovered card shows an exit code: %v", facts)
	}
	if lines := cardTimeLines(d); len(lines) != 1 || !strings.HasPrefix(lines[0], "Recovered {{DATE(") {
		t.Errorf("time lines = %q, want one Recovered line", lines)
	}

	d.Trigger = TriggerDiskPct
	if got := cardFacts(t, d)["Lasted"]; got != "5h 29m" {
		t.Errorf("disk recovery Lasted = %q, want 5h 29m", got)
	}

	d.Details.OutageSeconds = nil
	if _, ok := cardFacts(t, d)["Lasted"]; ok {
		t.Error("a recovery with no known duration still has a duration row")
	}
}

func TestDurationText(t *testing.T) {
	t.Parallel()
	for secs, want := range map[int]string{
		-5: "0s", 0: "0s", 40: "40s", 60: "1m", 12*60 + 59: "12m", 3600: "1h", 5*3600 + 29*60: "5h 29m",
		86400: "1d", 2*86400 + 3*3600 + 59*60: "2d 3h",
	} {
		if got := durationText(secs); got != want {
			t.Errorf("durationText(%d) = %q, want %q", secs, got, want)
		}
	}
}

func TestAdaptiveCardOpenInAtlasAction(t *testing.T) {
	t.Parallel()
	d := containerExitDelivery()
	if _, ok := buildCard(d, "")["actions"]; ok {
		t.Error("a card with no public URL has actions")
	}
	if _, ok := adaptiveCard(d)["actions"]; ok {
		t.Error("adaptiveCard has actions")
	}

	for _, tc := range []struct {
		d    Delivery
		want string
	}{
		{d, "https://atlas.example.test/containers"},
		{Delivery{Kind: KindFiring, Trigger: TriggerNodeDown, NodeID: "n1"}, "https://atlas.example.test/nodes"},
		{Delivery{Kind: KindFiring, Trigger: TriggerRAMPct, NodeID: "n1"}, "https://atlas.example.test/nodes"},
		{Delivery{Kind: KindFiring, Trigger: TriggerDiskPct, NodeID: "n1"}, "https://atlas.example.test/disks"},
		{Delivery{Kind: KindFiring, Trigger: TriggerServiceFailed, NodeID: "n1"}, "https://atlas.example.test/services"},
		{Delivery{Kind: KindRecovered, Trigger: TriggerWebsiteDown, MonitorID: "m 1"}, "https://atlas.example.test/websites?monitor=m+1"},
		{Delivery{Kind: KindFiring, Trigger: TriggerDatabaseDown, MonitorID: "m2"}, "https://atlas.example.test/databases"},
		{Delivery{Kind: KindTest}, "https://atlas.example.test/notifications"},
	} {
		actions, ok := buildCard(tc.d, "https://atlas.example.test/")["actions"].([]map[string]any)
		if !ok || len(actions) != 1 {
			t.Fatalf("%s: actions = %v, want one", tc.d.Trigger, actions)
		}
		a := actions[0]
		if a["type"] != "Action.OpenUrl" || a["title"] != "Open in Atlas" || a["url"] != tc.want {
			t.Errorf("%s: action = %v, want Open in Atlas to %s", tc.d.Trigger, a, tc.want)
		}
	}
}

// TestTeamsSenderLinksOnlyWithAPublicURL sends through TeamsSender itself,
// with and without a public URL.
func TestTeamsSenderLinksOnlyWithAPublicURL(t *testing.T) {
	// Not t.Parallel(): mutates TeamsAllowedHostSuffixes, see
	// allowTestServerHost.
	var bodies []string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
	}))
	defer srv.Close()
	allowTestServerHost(t, "127.0.0.1")

	channel := Channel{Type: ChannelTeams, Config: map[string]any{}}
	for _, publicURL := range []string{"", "https://atlas.example.test"} {
		sender := (&TeamsSender{client: srv.Client()}).WithPublicURL(publicURL)
		if err := sender.Send(context.Background(), channel, teamsSecretJSON(srv.URL), containerExitDelivery()); err != nil {
			t.Fatalf("Send: %v", err)
		}
	}
	if len(bodies) != 2 {
		t.Fatalf("got %d requests, want 2", len(bodies))
	}
	if strings.Contains(bodies[0], "Open in Atlas") || strings.Contains(bodies[0], `"actions"`) {
		t.Errorf("no public URL, but the card links to Atlas: %s", bodies[0])
	}
	if !strings.Contains(bodies[1], `"url":"https://atlas.example.test/containers"`) {
		t.Errorf("card does not link to the containers page: %s", bodies[1])
	}
}
