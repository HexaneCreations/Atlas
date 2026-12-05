package v1

import (
	"slices"
	"testing"
	"time"

	"github.com/hexane/atlas/internal/storage/metric"
)

func latestValue(name string, labels map[string]string, value float64, at time.Time) metric.LatestValue {
	return metric.LatestValue{Metric: name, Labels: labels, Value: value, Time: at}
}

func TestBuildNodeMemoryTopsEachListSeparately(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	values := []metric.LatestValue{
		latestValue("system.memory.usage", nil, 71.5, now),
		latestValue("system.memory.cached", nil, 2e9, now),
		latestValue("system.memory.buffers", nil, 1e8, now),
		latestValue("system.memory.total", nil, 8e9, now),
	}
	for i, name := range []string{"a", "b", "c", "d", "e", "f"} {
		values = append(values, latestValue("docker.container.memory.usage",
			map[string]string{"container": name, "compose_project": "shop"}, float64(i+1)*1e8, now))
	}
	values = append(values,
		latestValue("docker.container.memory.limit", map[string]string{"container": "f"}, 1e9, now),
		latestValue("docker.container.memory.percent", map[string]string{"container": "f"}, 60, now),
		// Stopped a minute ago: its row lingers in metric_latest.
		latestValue("docker.container.memory.usage", map[string]string{"container": "gone"}, 9e9, now.Add(-time.Minute)),
	)
	for i, name := range []string{"postgres", "atlas", "node", "nginx", "sshd", "cron"} {
		values = append(values, latestValue("process.top.memory", map[string]string{"process": name}, float64(10-i)*1e7, now))
	}
	// Dropped out of the top N on the last run.
	values = append(values, latestValue("process.top.memory", map[string]string{"process": "old"}, 9e9, now.Add(-30*time.Second)))

	got := buildNodeMemory("node-1", values)

	if got.State != MemoryConsumersOK {
		t.Fatalf("state = %q, want ok", got.State)
	}
	if got.Host == nil || got.Host.UsedPercent != 71.5 || *got.Host.CachedBytes != 2e9 || *got.Host.BuffersBytes != 1e8 {
		t.Fatalf("host = %+v", got.Host)
	}
	var cnames []string
	for _, c := range got.Containers {
		cnames = append(cnames, c.Name)
	}
	if want := []string{"f", "e", "d", "c", "b"}; !slices.Equal(cnames, want) {
		t.Errorf("containers = %v, want %v", cnames, want)
	}
	if f := got.Containers[0]; f.LimitBytes == nil || *f.LimitBytes != 1e9 || f.Percent == nil || *f.Percent != 60 || f.ComposeProject != "shop" {
		t.Errorf("container f = %+v, want its limit, percent and compose project", f)
	}
	if e := got.Containers[1]; e.LimitBytes != nil || e.Percent != nil {
		t.Errorf("an unlimited container carries a limit: %+v", e)
	}
	var pnames []string
	for _, p := range got.Processes {
		pnames = append(pnames, p.Name)
	}
	if want := []string{"postgres", "atlas", "node", "nginx", "sshd"}; !slices.Equal(pnames, want) {
		t.Errorf("processes = %v, want %v", pnames, want)
	}
}

func TestBuildNodeMemoryEmptyStates(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	none := buildNodeMemory("node-1", nil)
	if none.State != MemoryConsumersNoData || none.Host != nil || none.Containers == nil || none.Processes == nil {
		t.Fatalf("no data = %+v, want no_data with empty, non-nil lists", none)
	}

	hostOnly := buildNodeMemory("node-1", []metric.LatestValue{latestValue("system.memory.usage", nil, 40, now)})
	if hostOnly.State != MemoryConsumersOK || len(hostOnly.Containers) != 0 || len(hostOnly.Processes) != 0 {
		t.Fatalf("host only = %+v", hostOnly)
	}
	if hostOnly.Host.CachedBytes != nil || hostOnly.Host.BuffersBytes != nil {
		t.Errorf("unreported cache or buffers must stay nil, got %+v", hostOnly.Host)
	}
}
