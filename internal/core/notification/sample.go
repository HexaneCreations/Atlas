package notification

import (
	"context"
	"fmt"
	"time"

	"github.com/hexane/atlas/internal/core/monitor"
	"github.com/hexane/atlas/internal/platform/errs"
)

// SampleType is one kind of card [Engine.SendSample] can preview.
type SampleType string

// The sample types.
const (
	SampleNodeDown            SampleType = "node_down"
	SampleNodeRecovered       SampleType = "node_recovered"
	SampleContainerExited     SampleType = "container_exited"
	SampleContainerRecovered  SampleType = "container_recovered"
	SampleDiskHigh            SampleType = "disk_high"
	SampleDiskRecovered       SampleType = "disk_recovered"
	SampleMemoryHigh          SampleType = "memory_high"
	SampleWebsiteDown         SampleType = "website_down"
	SampleWebsiteRecovered    SampleType = "website_recovered"
	SampleDatabaseDown        SampleType = "database_down"
	SampleDatabaseRecovered   SampleType = "database_recovered"
	SampleDatabaseLoginFailed SampleType = "database_login_failed"
)

// SampleTypes is every sample type, in presentation order.
var SampleTypes = []SampleType{
	SampleNodeDown, SampleNodeRecovered, SampleContainerExited, SampleContainerRecovered,
	SampleDiskHigh, SampleDiskRecovered, SampleMemoryHigh, SampleWebsiteDown, SampleWebsiteRecovered,
	SampleDatabaseDown, SampleDatabaseRecovered, SampleDatabaseLoginFailed,
}

// ParseSampleType validates a sample type.
func ParseSampleType(s string) (SampleType, error) {
	for _, t := range SampleTypes {
		if string(t) == s {
			return t, nil
		}
	}
	return "", errs.New(errs.CodeInvalidArgument, "unknown sample type %q", s).
		WithOp("notification.ParseSampleType").WithDetail("field", "type")
}

// The fixed, fake subjects every sample card shows. Addresses are from
// TEST-NET-1 (RFC 5737) and host names from example.com (RFC 2606), so none
// can ever name something real.
const (
	SampleNodeID       = "sample-node"
	SampleNodeName     = "sample-node"
	SampleNodeAddress  = "192.0.2.10"
	SampleContainer    = "sample-container"
	SampleMountpoint   = "/data"
	SampleMonitorID    = "sample-monitor"
	SampleWebsiteName  = "Sample website"
	SampleWebsiteHost  = "sample.example.com"
	SampleDatabaseName = "Sample database"
	SampleDatabaseHost = "192.0.2.20:5432"
)

// Synthetic marks a card that is not a real alert.
type Synthetic string

// The synthetic marks.
const (
	SyntheticNone   Synthetic = ""
	SyntheticSample Synthetic = "sample"
	SyntheticTest   Synthetic = "test"
)

// syntheticMarks are a synthetic card's title prefix and footer line.
func syntheticMarks(s Synthetic) (prefix, footer string) {
	switch s {
	case SyntheticSample:
		return "SAMPLE: ", "This is a sample card, not a real alert."
	case SyntheticTest:
		return "TEST: ", "This is a test, not a real incident."
	}
	return "", ""
}

// sampleDelivery is the delivery a sample of t renders: fixed fake data in
// the shape the evaluator gives the real alert.
func sampleDelivery(t SampleType, now time.Time) Delivery {
	ptr := func(v int) *int { return &v }
	outage := ptr(5*3600 + 29*60)
	downSince := now.Add(-time.Duration(*outage) * time.Second)
	firing := func(trigger Trigger, sev Severity, title, message string) Delivery {
		return Delivery{Kind: KindFiring, Trigger: trigger, Severity: sev, Title: title, Message: message}
	}
	recovered := func(trigger Trigger, sev Severity, title, message string) Delivery {
		d := firing(trigger, sev, title, message)
		d.Kind, d.Details = KindRecovered, MonitorDetails{DownSince: &downSince, OutageSeconds: outage}
		return d
	}

	var d Delivery
	switch t {
	case SampleNodeDown:
		d = firing(TriggerNodeDown, SeverityCritical, "Node unreachable", "the node has not reported for "+silenceText(7*time.Minute))
	case SampleNodeRecovered:
		d = recovered(TriggerNodeDown, SeverityCritical, "Node unreachable", "the node is reporting again")
	case SampleContainerExited:
		d = firing(TriggerContainerExit, SeverityCritical, "Container exited",
			fmt.Sprintf("container %s exited with code %s", SampleContainer, exitCodeText(137)))
		d.Details.ExitCode = ptr(137)
	case SampleContainerRecovered:
		d = recovered(TriggerContainerExit, SeverityCritical, "Container exited", "container "+SampleContainer+" is running")
	case SampleDiskHigh:
		d = firing(TriggerDiskPct, SeverityCritical, "Disk usage critical", SampleMountpoint+" is at 95.2%")
	case SampleDiskRecovered:
		d = recovered(TriggerDiskPct, SeverityWarning, "Disk usage warning", SampleMountpoint+" is at 61.0%")
	case SampleMemoryHigh:
		d = firing(TriggerRAMPct, SeverityWarning, "RAM usage warning", "RAM is at 91.4%")
	case SampleWebsiteDown:
		d = firing(TriggerWebsiteDown, SeverityCritical, "Website down", "The website is down: "+failureText("timeout")+".")
		d.Details = MonitorDetails{Failure: "timeout", DownSince: &downSince}
	case SampleWebsiteRecovered:
		d = recovered(TriggerWebsiteDown, SeverityCritical, "Website down", "The website is up again.")
		d.Details.StatusCode, d.Details.ResponseMS = ptr(200), ptr(142)
	case SampleDatabaseDown:
		d = firing(TriggerDatabaseDown, SeverityCritical, "Database down",
			"The database is down. "+monitor.DatabaseFailureMessage(monitor.FailureConnect))
		d.Details = MonitorDetails{Failure: string(monitor.FailureConnect), DownSince: &downSince}
	case SampleDatabaseRecovered:
		d = recovered(TriggerDatabaseDown, SeverityCritical, "Database down", "The database is up again.")
		d.Details.ResponseMS = ptr(12)
	case SampleDatabaseLoginFailed:
		d = firing(TriggerDatabaseDown, SeverityWarning, "Database down",
			"The database is down. "+monitor.DatabaseFailureMessage(monitor.FailureAuth))
		d.Details = MonitorDetails{Failure: string(monitor.FailureAuth), DownSince: &downSince}
	}

	switch d.Trigger.SubjectKind() {
	case SubjectMonitor:
		d.MonitorID, d.MonitorName, d.MonitorHost = SampleMonitorID, SampleWebsiteName, SampleWebsiteHost
	case SubjectDatabase:
		d.MonitorID, d.MonitorName, d.MonitorHost = SampleMonitorID, SampleDatabaseName, SampleDatabaseHost
	default:
		d.NodeID, d.NodeName, d.NodeAddress = SampleNodeID, SampleNodeName, SampleNodeAddress
	}
	switch d.Trigger {
	case TriggerContainerExit:
		d.Subject = SampleContainer
	case TriggerDiskPct:
		d.Subject = SampleMountpoint
	}
	d.EventID, d.CreatedAt, d.Synthetic = "sample-"+string(t), now, SyntheticSample
	return d
}

// SendSample sends one sample card of type t to channelID only, for an
// operator to see what an alert looks like there. It is a preview, not an
// alert: nothing is evaluated, no state is written and no delivery is
// recorded. Only a Teams channel renders the card, so only a Teams channel
// is accepted.
func (e *Engine) SendSample(ctx context.Context, channelID string, t SampleType) (SendTestOutcome, error) {
	const op = "notification.Engine.SendSample"
	channel, err := e.channels.GetChannel(ctx, channelID)
	if err != nil {
		return SendTestOutcome{}, err
	}
	if channel.Type != ChannelTeams {
		return SendTestOutcome{}, errs.New(errs.CodeInvalidArgument, "sample cards can only be sent to a Teams channel").
			WithOp(op).WithDetail("field", "channel_id")
	}
	sender, ok := e.senders[channel.Type]
	if !ok {
		return SendTestOutcome{Error: SendErrorCategory(noSenderError(channel.Type))}, nil
	}
	d := sampleDelivery(t, time.Now())
	d.ChannelID, d.ChannelType = channel.ID, channel.Type

	secret, err := e.channels.ChannelSecret(ctx, channel.ID)
	if err == nil {
		err = sender.Send(ctx, channel, secret, d)
	}
	if err != nil {
		return SendTestOutcome{Error: SendErrorCategory(err)}, nil
	}
	return SendTestOutcome{Delivered: true}, nil
}
