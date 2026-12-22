package notification

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/hexane/atlas/internal/platform/errs"
)

// TeamsSecret is a "teams" channel's sealed secret, decoded: just the
// destination URL. The URL is the whole credential this channel type
// needs — a Teams Workflow trusts whoever holds its URL, and its sig=
// query parameter *is* that trust — so it lives only in the sealed
// secret_ciphertext, opened through Repository.ChannelSecret, never in
// Channel.Config: config is stored as plain jsonb, and a "teams" channel's
// config carries no fields at all.
type TeamsSecret struct {
	URL string `json:"url"`
}

// DecodeTeamsSecret reads a "teams" channel's decrypted secret.
func DecodeTeamsSecret(secret string) (TeamsSecret, error) {
	const op = "notification.DecodeTeamsSecret"
	var s TeamsSecret
	if err := json.Unmarshal([]byte(secret), &s); err != nil {
		return TeamsSecret{}, errs.New(errs.CodeInvalidArgument, "the teams channel secret is not valid JSON").WithOp(op).WithDetail("field", "url")
	}
	if s.URL == "" {
		return TeamsSecret{}, errs.New(errs.CodeInvalidArgument, "a teams channel secret needs a url").WithOp(op).WithDetail("field", "url")
	}
	return s, nil
}

// Validate checks a TeamsSecret: https, within the length cap, no
// userinfo, and a host ending in one of [TeamsAllowedHostSuffixes].
func (s TeamsSecret) Validate() error {
	return validateDestinationURL(s.URL, TeamsAllowedHostSuffixes, "notification.TeamsSecret.Validate")
}

// Masked is what a reader who can see this channel exists, but must not
// see where it points, is shown: the host only.
func (s TeamsSecret) Masked() map[string]any {
	return map[string]any{"url": maskURL(s.URL)}
}

// cardTimeFormat is the UTC time in a card's plain-text fallback.
const cardTimeFormat = "2006-01-02 15:04 UTC"

// cardTimestamp is a time as the strict RFC 3339 form the Adaptive Card
// {{DATE()}} and {{TIME()}} functions accept.
func cardTimestamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05Z") }

// cardLocalTime renders t in each reader's own time zone.
func cardLocalTime(t time.Time) string {
	ts := cardTimestamp(t)
	return "{{DATE(" + ts + ", SHORT)}} at {{TIME(" + ts + ")}}"
}

// adaptiveCard builds the card with no "Open in Atlas" action.
func adaptiveCard(d Delivery) map[string]any { return buildCard(d, "") }

// buildCard builds a plain Adaptive Card 1.4: a kind-aware, coloured title,
// the times (in the reader's own time zone), the facts the delivery
// carries (any empty one left out), the rendered message and, when
// publicURL is set, a link to the relevant Atlas page.
//
// Delivery carries no separate "value" or "since" field — those live on
// the evaluator's [State], which a [Sender] never sees — so they reach the
// card only as far as the evaluator wrote them into the message or
// [Delivery.Details].
func buildCard(d Delivery, publicURL string) map[string]any {
	var facts []map[string]any
	addFact := func(title, value string) {
		if value != "" {
			facts = append(facts, map[string]any{"title": title, "value": value})
		}
	}
	switch d.Kind {
	case KindTest:
	case KindRecovered:
		addFact("Status", "Resolved")
		if d.Details.OutageSeconds != nil {
			addFact(recoveredDurationLabel(d.Trigger), durationText(*d.Details.OutageSeconds))
		}
	default:
		if d.Trigger == TriggerNodeEnrolled {
			break // an announcement, not a problem: no severity to show
		}
		addFact("Severity", string(d.Severity))
	}
	if d.MonitorID != "" {
		for _, f := range monitorFacts(d) {
			addFact(f[0], f[1])
		}
	} else {
		nodeFact := "Node"
		if d.Trigger == TriggerNodeEnrolled {
			nodeFact = "Server"
		}
		addFact(nodeFact, nodeLabel(d.NodeID, d.NodeName))
		addFact("Address", d.NodeAddress)
		addFact("Subject", d.Subject)
		if d.Details.ExitCode != nil {
			addFact("Exit code", exitCodeText(*d.Details.ExitCode))
		}
	}

	title := map[string]any{"type": "TextBlock", "text": cardTitle(d), "weight": "Bolder", "size": "Medium", "wrap": true}
	if c := cardTitleColor(d); c != "" {
		title["color"] = c
	}
	body := []map[string]any{title}
	for _, line := range cardTimeLines(d) {
		body = append(body, map[string]any{"type": "TextBlock", "text": line, "isSubtle": true, "spacing": "None", "wrap": true})
	}
	if len(facts) > 0 {
		body = append(body, map[string]any{"type": "FactSet", "facts": facts})
	}
	body = append(body, map[string]any{"type": "TextBlock", "text": d.Message, "wrap": true})
	if _, footer := syntheticMarks(d.Synthetic); footer != "" {
		body = append(body, map[string]any{"type": "TextBlock", "text": footer, "weight": "Bolder", "isSubtle": true, "wrap": true})
	}
	card := map[string]any{
		"$schema":      "http://adaptivecards.io/schemas/adaptive-card.json",
		"type":         "AdaptiveCard",
		"version":      "1.4",
		"body":         body,
		"fallbackText": cardFallbackText(d),
	}
	if link := atlasLink(publicURL, d); link != "" {
		card["actions"] = []map[string]any{{"type": "Action.OpenUrl", "title": "Open in Atlas", "url": link}}
	}
	return card
}

// cardTimeLines are the card's times, each shown in the reader's own time
// zone.
func cardTimeLines(d Delivery) []string {
	var lines []string
	if !d.CreatedAt.IsZero() {
		verb := "Fired"
		switch d.Kind {
		case KindRecovered:
			verb = "Recovered"
		case KindTest:
			verb = "Sent"
		}
		if d.Trigger == TriggerNodeEnrolled {
			verb = "Joined"
		}
		lines = append(lines, verb+" "+cardLocalTime(d.CreatedAt))
	}
	x := d.Details
	if x.DownSince != nil && d.Kind != KindRecovered {
		lines = append(lines, "Down since "+cardLocalTime(*x.DownSince))
	}
	if x.CertExpiresAt != nil {
		lines = append(lines, "Certificate expires "+cardLocalTime(*x.CertExpiresAt))
	}
	return lines
}

// cardFallbackText is the card's plain-text summary, for clients that
// cannot render the card; its time is UTC.
func cardFallbackText(d Delivery) string {
	lines := []string{cardTitle(d)}
	if d.Message != "" {
		lines = append(lines, d.Message)
	}
	if !d.CreatedAt.IsZero() {
		lines = append(lines, d.CreatedAt.UTC().Format(cardTimeFormat))
	}
	if _, footer := syntheticMarks(d.Synthetic); footer != "" {
		lines = append(lines, footer)
	}
	return strings.Join(lines, "\n")
}

// monitorFacts are a monitor delivery's card facts, in order, as (title,
// value) pairs; an empty value is left out by the caller. Only the URL's
// host is ever shown. Times are not facts: see [cardTimeLines].
func monitorFacts(d Delivery) [][2]string {
	x := d.Details
	facts := [][2]string{{"Website", monitorLabel(d)}, {"Host", d.MonitorHost}}
	if d.Trigger.SubjectKind() == SubjectDatabase {
		facts = [][2]string{{"Database", monitorLabel(d)}, {"Address", d.MonitorHost}}
	}
	if x.Failure != "" {
		facts = append(facts, [2]string{"Failure", x.Failure})
	}
	if x.StatusCode != nil {
		facts = append(facts, [2]string{"Status code", fmt.Sprint(*x.StatusCode)})
	}
	if x.ResponseMS != nil {
		facts = append(facts, [2]string{"Response time", fmt.Sprintf("%d ms", *x.ResponseMS)})
	}
	if x.CertDaysLeft != nil {
		facts = append(facts, [2]string{"Days remaining", fmt.Sprint(*x.CertDaysLeft)})
	}
	return facts
}

func monitorLabel(d Delivery) string {
	if d.MonitorName != "" {
		return d.MonitorName
	}
	return d.MonitorID
}

// nodeLabel names a node for a reader: its hostname, or the full id when
// no name is known.
func nodeLabel(nodeID, name string) string {
	if name != "" {
		return name
	}
	return nodeID
}

// cardTitle is a plain-language title, subject first: "Container stopped:
// web" when firing, "Recovered: web is running again" on recovery. A
// trigger with no wording here, or a delivery with no subject name, falls
// back to the delivery's own title.
func cardTitle(d Delivery) string {
	prefix, _ := syntheticMarks(d.Synthetic)
	return prefix + plainTitle(d)
}

func plainTitle(d Delivery) string {
	if d.Kind == KindTest {
		return d.Title
	}
	firing, recovered := triggerTitles(d)
	if firing == "" {
		firing = d.Title
	}
	switch d.Kind {
	case KindEscalated:
		return "Escalated: " + firing
	case KindRecovered:
		if recovered == "" {
			return "Recovered: " + d.Title
		}
		return "Recovered: " + recovered
	case KindFlapping:
		return "Flapping: " + firing
	default:
		return firing
	}
}

// triggerTitles are d's firing and recovered titles; both "" when the
// subject has no name to put in them.
func triggerTitles(d Delivery) (firing, recovered string) {
	node := nodeLabel(d.NodeID, d.NodeName)
	subject, monitor := d.Subject, monitorLabel(d)
	named := func(prefix, name, back string) (string, string) {
		if name == "" {
			return "", ""
		}
		return prefix + ": " + name, name + " " + back
	}
	switch d.Trigger {
	case TriggerNodeDown:
		return named("Node unreachable", node, "is reporting again")
	case TriggerNodeEnrolled:
		return named("New server joined", node, "")
	case TriggerDiskPct:
		if subject != "" && node != "" {
			subject += " on " + node
		}
		return named("Disk usage high", subject, "is back below the threshold")
	case TriggerRAMPct:
		if node == "" {
			return "", ""
		}
		return "Memory usage high: " + node, node + " memory is back below the threshold"
	case TriggerContainerExit:
		return named("Container stopped", subject, "is running again")
	case TriggerContainerRestart:
		return named("Container restarting", subject, "has stopped restarting")
	case TriggerServiceFailed:
		return named("Service down", subject, "is running again")
	case TriggerWebsiteDown:
		return named("Website down", monitor, "is up again")
	case TriggerWebsiteCertExpiry:
		return named("Certificate expiring", monitor, "has a renewed certificate")
	case TriggerDatabaseDown:
		return named("Database down", monitor, "is reachable again")
	}
	return "", ""
}

// recoveredDurationLabel names how long a recovered condition lasted.
func recoveredDurationLabel(t Trigger) string {
	switch t {
	case TriggerNodeDown, TriggerContainerExit, TriggerServiceFailed, TriggerWebsiteDown, TriggerDatabaseDown:
		return "Down for"
	}
	return "Lasted"
}

// durationText is a duration for a reader, to its two largest units:
// "2d 3h", "5h 29m", "12m", "40s".
func durationText(seconds int) string {
	if seconds < 0 {
		seconds = 0
	}
	d, h, m, s := seconds/86400, seconds%86400/3600, seconds%3600/60, seconds%60
	pair := func(a int, au string, b int, bu string) string {
		if b == 0 {
			return fmt.Sprintf("%d%s", a, au)
		}
		return fmt.Sprintf("%d%s %d%s", a, au, b, bu)
	}
	switch {
	case d > 0:
		return pair(d, "d", h, "h")
	case h > 0:
		return pair(h, "h", m, "m")
	case m > 0:
		return fmt.Sprintf("%dm", m)
	}
	return fmt.Sprintf("%ds", s)
}

// atlasLink is the Atlas page for d under publicURL; "" when publicURL is
// not set.
func atlasLink(publicURL string, d Delivery) string {
	if publicURL == "" {
		return ""
	}
	path := "/"
	switch d.Trigger {
	case TriggerNodeDown, TriggerRAMPct, TriggerNodeEnrolled:
		path = "/nodes"
	case TriggerDiskPct:
		path = "/disks"
	case TriggerContainerExit, TriggerContainerRestart:
		path = "/containers"
	case TriggerServiceFailed:
		path = "/services"
	case TriggerWebsiteDown, TriggerWebsiteCertExpiry:
		path = "/websites"
		if d.MonitorID != "" && d.Synthetic == SyntheticNone {
			path += "?monitor=" + url.QueryEscape(d.MonitorID)
		}
	case TriggerDatabaseDown:
		path = "/databases"
	}
	if d.Kind == KindTest {
		path = "/notifications"
	}
	return strings.TrimRight(publicURL, "/") + path
}

// cardTitleColor is the title's Adaptive Card colour; "" keeps the default.
func cardTitleColor(d Delivery) string {
	switch d.Kind {
	case KindRecovered:
		return "Good"
	case KindTest, KindFlapping:
		return ""
	}
	if d.Trigger == TriggerNodeEnrolled {
		return "Accent"
	}
	switch d.Severity {
	case SeverityCritical:
		return "Attention"
	case SeverityWarning:
		return "Warning"
	}
	return ""
}

// teamsEnvelope is the message Teams Workflows expects a webhook POST to
// carry: a single Adaptive Card attachment.
type teamsEnvelope struct {
	Type        string            `json:"type"`
	Attachments []teamsAttachment `json:"attachments"`
}

type teamsAttachment struct {
	ContentType string         `json:"contentType"`
	ContentURL  *string        `json:"contentUrl"`
	Content     map[string]any `json:"content"`
}

// TeamsSender delivers a notification as a Teams Workflows Adaptive Card.
type TeamsSender struct {
	client    *http.Client
	publicURL string
}

// NewTeamsSender builds a TeamsSender with the SSRF-guarded client every
// HTTP-based sender uses.
func NewTeamsSender() *TeamsSender {
	return &TeamsSender{client: newGuardedClient(DefaultSendTimeout)}
}

// WithPublicURL sets the https base URL Atlas is served on, which cards
// link to with an "Open in Atlas" action; "" leaves the action out.
func (s *TeamsSender) WithPublicURL(publicURL string) *TeamsSender {
	s.publicURL = publicURL
	return s
}

// Send implements [Sender]. secret is this call's one use of the
// channel's decrypted URL: it is read into teamsSecret below and nothing
// derived from it — not the URL, not even in an error — leaves this
// function except inside the request Go's own http.Client sends.
func (s *TeamsSender) Send(ctx context.Context, channel Channel, secret string, d Delivery) error {
	teamsSecret, err := DecodeTeamsSecret(secret)
	if err != nil {
		return err
	}
	if err := teamsSecret.Validate(); err != nil {
		return err
	}

	body, err := json.Marshal(teamsEnvelope{
		Type: "message",
		Attachments: []teamsAttachment{{
			ContentType: "application/vnd.microsoft.card.adaptive",
			ContentURL:  nil,
			Content:     buildCard(d, s.publicURL),
		}},
	})
	if err != nil {
		return fmt.Errorf("encode teams payload: %w", err)
	}
	if len(body) > DefaultRequestBodyLimit {
		return ErrRequestTooLarge
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, teamsSecret.URL, bytes.NewReader(body))
	if err != nil {
		return wrapSendError("build teams request", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := s.client.Do(req)
	if err != nil {
		return wrapSendError("deliver to teams", err)
	}
	snippet := readLimitedResponse(resp, DefaultResponseBodyLimit)

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return ErrRedirectRefused
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return statusError("teams destination", resp.StatusCode, snippet)
	}
	return nil
}

var _ Sender = (*TeamsSender)(nil)
