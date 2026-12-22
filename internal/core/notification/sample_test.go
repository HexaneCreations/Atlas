package notification

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"
)

// sampleNames are the only subject names and addresses a sample card may
// show.
var sampleNames = []string{SampleNodeName, SampleNodeAddress, SampleContainer, SampleMountpoint,
	SampleWebsiteName, SampleWebsiteHost, SampleDatabaseName, SampleDatabaseHost}

func TestSampleCardsAreMarkedAndUseOnlyFakeData(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	ipRE := regexp.MustCompile(`\b\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}\b`)
	hostRE := regexp.MustCompile(`[a-z0-9-]+(\.[a-z0-9-]+)+\.(com|net|org|io|test)\b`)
	for _, typ := range SampleTypes {
		d := sampleDelivery(typ, now)
		card := buildCard(d, "https://atlas.example.test")
		raw, _ := json.Marshal(card)
		body := string(raw)

		title := card["body"].([]map[string]any)[0]["text"].(string)
		if !strings.HasPrefix(title, "SAMPLE: ") {
			t.Errorf("%s: title %q is not marked as a sample", typ, title)
		}
		if !strings.Contains(body, "This is a sample card, not a real alert.") {
			t.Errorf("%s: no sample footer: %s", typ, body)
		}
		if !strings.Contains(card["fallbackText"].(string), "sample card") {
			t.Errorf("%s: plain-text summary is not marked as a sample", typ)
		}
		for _, ip := range ipRE.FindAllString(body, -1) {
			if !strings.HasPrefix(ip, "192.0.2.") {
				t.Errorf("%s: address %s is not from TEST-NET-1", typ, ip)
			}
		}
		for _, host := range hostRE.FindAllString(body, -1) {
			if !strings.HasSuffix(host, ".example.com") && !strings.HasSuffix(host, ".example.test") && host != "adaptivecards.io" {
				t.Errorf("%s: host %s is not a reserved example name", typ, host)
			}
		}
		if strings.Contains(body, "monitor=") {
			t.Errorf("%s: a sample links to a real monitor: %s", typ, body)
		}
		named := false
		for _, n := range sampleNames {
			named = named || strings.Contains(title, n)
		}
		if !named {
			t.Errorf("%s: title %q names none of the sample subjects", typ, title)
		}
	}
}

func TestSampleCardContents(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	for typ, want := range map[SampleType][]string{
		SampleNodeDown:            {"SAMPLE: Node unreachable: sample-node", `"value":"critical"`, "192.0.2.10"},
		SampleContainerExited:     {"SAMPLE: Container stopped: sample-container", "137 (killed or out of memory)"},
		SampleContainerRecovered:  {"SAMPLE: Recovered: sample-container is running again", `"Resolved"`, `"Down for"`, `"5h 29m"`},
		SampleDiskRecovered:       {"SAMPLE: Recovered: /data on sample-node", `"Lasted"`},
		SampleWebsiteRecovered:    {"SAMPLE: Recovered: Sample website is up again", `"5h 29m"`},
		SampleDatabaseLoginFailed: {"SAMPLE: Database down: Sample database", `"value":"warning"`, "Login failed"},
	} {
		raw, _ := json.Marshal(buildCard(sampleDelivery(typ, now), ""))
		for _, w := range want {
			if !strings.Contains(string(raw), w) {
				t.Errorf("%s: card lacks %s: %s", typ, w, raw)
			}
		}
	}
}

func TestParseSampleType(t *testing.T) {
	t.Parallel()
	for _, typ := range SampleTypes {
		if got, err := ParseSampleType(string(typ)); err != nil || got != typ {
			t.Errorf("ParseSampleType(%q) = %q, %v", typ, got, err)
		}
	}
	for _, bad := range []string{"", "node", "NODE_DOWN", "website_cert_expiry"} {
		if _, err := ParseSampleType(bad); err == nil {
			t.Errorf("ParseSampleType(%q) accepted", bad)
		}
	}
}

func TestSendSampleSendsToTheOneChannelAndStoresNothing(t *testing.T) {
	t.Parallel()
	channels := newFakeChannelStore(
		Channel{ID: "a", Name: "a", Type: ChannelTeams, Enabled: true, MinSeverity: SeverityWarning},
		Channel{ID: "b", Name: "b", Type: ChannelTeams, Enabled: true, MinSeverity: SeverityWarning},
		Channel{ID: "w", Name: "w", Type: ChannelWebhook, Enabled: true, MinSeverity: SeverityWarning},
	)
	deliveries := newFakeDeliveryStore()
	teams, webhook := &recordingSender{}, &recordingSender{}
	e := NewEngine(Options{Channels: channels, Deliveries: deliveries,
		Senders: map[ChannelType]Sender{ChannelTeams: teams, ChannelWebhook: webhook}})

	out, err := e.SendSample(context.Background(), "b", SampleContainerExited)
	if err != nil || !out.Delivered {
		t.Fatalf("SendSample = %+v, %v", out, err)
	}
	if len(teams.sent) != 1 || teams.sent[0].ChannelID != "b" || teams.sent[0].Synthetic != SyntheticSample {
		t.Errorf("sent = %+v, want one sample to b", teams.sent)
	}
	if len(webhook.sent) != 0 || len(deliveries.deliveries) != 0 {
		t.Errorf("a sample reached a webhook or the delivery log: %+v %+v", webhook.sent, deliveries.deliveries)
	}

	if _, err := e.SendSample(context.Background(), "w", SampleNodeDown); err == nil {
		t.Error("a sample was accepted for a webhook channel")
	}
	if len(webhook.sent) != 0 {
		t.Errorf("a webhook received a sample: %+v", webhook.sent)
	}
}
