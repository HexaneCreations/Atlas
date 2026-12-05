package v1

import (
	"cmp"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/hexane/atlas/internal/core/pageauthz"
	"github.com/hexane/atlas/internal/core/user"
	"github.com/hexane/atlas/internal/platform/errs"
	"github.com/hexane/atlas/internal/platform/httpx"
	"github.com/hexane/atlas/internal/storage/metric"
)

const (
	memoryConsumersTop = 5
	// memoryConsumersWindow is how old a series may be and still count as
	// current: several collection intervals, as for /metrics/latest.
	memoryConsumersWindow = 5 * time.Minute
	// memoryBatchSkew is how far a series may trail its metric's newest
	// sample and still be from the same collection run. Every sample of a
	// run carries the same timestamp, so a container that stopped or a
	// process that dropped out of the top N falls behind by an interval.
	memoryBatchSkew = 2 * time.Second
)

// Memory consumer states. ok means at least one list or the host figure has
// data; it does not promise both lists do.
const (
	MemoryConsumersOK       = "ok"
	MemoryConsumersArchived = "archived"
	MemoryConsumersNoData   = "no_data"
)

// NodeMemoryResponse is a node's current memory consumers.
//
// Containers and processes are separate measurements and overlap: a
// container's processes also appear among the host processes. Neither list is
// subtracted from the other or from the host figure.
type NodeMemoryResponse struct {
	NodeID string `json:"node_id"`
	// State is ok, archived (nothing is read for a retired node) or no_data.
	State string `json:"state"`
	// Host is nil when the node has no current host memory sample.
	Host *HostMemory `json:"host"`
	// Containers is the top containers by docker.container.memory.usage:
	// cgroup usage less inactive page cache, so active page cache counts.
	Containers []ContainerMemory `json:"containers"`
	// Processes is the top process names by summed resident set size
	// (process.top.memory). RSS counts shared pages in every process.
	Processes []ProcessMemory `json:"processes"`
}

// HostMemory is the node-wide memory figure the ram_pct alert reads.
type HostMemory struct {
	UsedPercent float64 `json:"used_percent"`
	// CachedBytes and BuffersBytes are reclaimable and not counted in
	// UsedPercent; nil where the platform does not report them.
	CachedBytes  *float64  `json:"cached_bytes"`
	BuffersBytes *float64  `json:"buffers_bytes"`
	TotalBytes   *float64  `json:"total_bytes"`
	Time         time.Time `json:"time"`
}

// ContainerMemory is one container's current memory usage.
type ContainerMemory struct {
	Name           string  `json:"name"`
	ComposeProject string  `json:"compose_project,omitempty"`
	ComposeService string  `json:"compose_service,omitempty"`
	UsageBytes     float64 `json:"usage_bytes"`
	// LimitBytes and Percent are nil for a container with no memory limit.
	LimitBytes *float64  `json:"limit_bytes"`
	Percent    *float64  `json:"percent"`
	Time       time.Time `json:"time"`
}

// ProcessMemory is one process name's summed resident set size.
type ProcessMemory struct {
	Name     string    `json:"name"`
	RSSBytes float64   `json:"rss_bytes"`
	Time     time.Time `json:"time"`
}

// NodeMemory reports a node's top memory consumers from the latest samples.
//
//	GET /api/v1/memory/consumers?node=<id>
func (h *Handler) NodeMemory(w http.ResponseWriter, r *http.Request) error {
	const op = "v1.Handler.NodeMemory"

	nodeID := strings.TrimSpace(r.URL.Query().Get("node"))
	if nodeID == "" {
		return errs.New(errs.CodeInvalidArgument, "the node parameter is required").
			WithOp(op).WithDetail("field", "node")
	}
	if _, err := h.requireNode(r, user.PermissionNodeRead, pageauthz.PageNodes); err != nil {
		return err
	}

	repo, err := h.repository()
	if err != nil {
		return err
	}
	node, err := repo.GetNode(r.Context(), nodeID)
	if err != nil {
		return err
	}
	if node.ArchivedAt != nil {
		httpx.JSON(w, r, http.StatusOK, emptyNodeMemory(nodeID, MemoryConsumersArchived))
		return nil
	}

	values, err := repo.Latest(r.Context(), nodeID, memoryConsumersWindow)
	if err != nil {
		return err
	}
	httpx.JSON(w, r, http.StatusOK, buildNodeMemory(nodeID, values))
	return nil
}

func emptyNodeMemory(nodeID, state string) NodeMemoryResponse {
	return NodeMemoryResponse{NodeID: nodeID, State: state, Containers: []ContainerMemory{}, Processes: []ProcessMemory{}}
}

func buildNodeMemory(nodeID string, values []metric.LatestValue) NodeMemoryResponse {
	out := emptyNodeMemory(nodeID, MemoryConsumersNoData)

	var host HostMemory
	hostSeen := false
	containers := map[string]*ContainerMemory{}
	var limits, percents []metric.LatestValue
	var procs []metric.LatestValue

	for _, v := range values {
		switch v.Metric {
		case "system.memory.usage":
			host.UsedPercent, host.Time, hostSeen = v.Value, v.Time, true
		case "system.memory.cached":
			host.CachedBytes = floatPtr(v.Value)
		case "system.memory.buffers":
			host.BuffersBytes = floatPtr(v.Value)
		case "system.memory.total":
			host.TotalBytes = floatPtr(v.Value)
		case "docker.container.memory.usage":
			name := v.Labels["container"]
			if name == "" {
				continue
			}
			containers[name] = &ContainerMemory{
				Name: name, ComposeProject: v.Labels["compose_project"], ComposeService: v.Labels["compose_service"],
				UsageBytes: v.Value, Time: v.Time,
			}
		case "docker.container.memory.limit":
			limits = append(limits, v)
		case "docker.container.memory.percent":
			percents = append(percents, v)
		case "process.top.memory":
			if v.Labels["process"] != "" {
				procs = append(procs, v)
			}
		}
	}
	if hostSeen {
		out.Host = &host
	}

	for _, v := range limits {
		if c, ok := containers[v.Labels["container"]]; ok && sameRun(c.Time, v.Time) {
			c.LimitBytes = floatPtr(v.Value)
		}
	}
	for _, v := range percents {
		if c, ok := containers[v.Labels["container"]]; ok && sameRun(c.Time, v.Time) {
			c.Percent = floatPtr(v.Value)
		}
	}

	cs := make([]ContainerMemory, 0, len(containers))
	for _, c := range containers {
		cs = append(cs, *c)
	}
	cs = latestRun(cs, func(c ContainerMemory) time.Time { return c.Time })
	slices.SortFunc(cs, func(a, b ContainerMemory) int {
		return cmp.Or(cmp.Compare(b.UsageBytes, a.UsageBytes), strings.Compare(a.Name, b.Name))
	})
	out.Containers = cs[:min(memoryConsumersTop, len(cs))]

	ps := make([]ProcessMemory, 0, len(procs))
	for _, v := range procs {
		ps = append(ps, ProcessMemory{Name: v.Labels["process"], RSSBytes: v.Value, Time: v.Time})
	}
	ps = latestRun(ps, func(p ProcessMemory) time.Time { return p.Time })
	slices.SortFunc(ps, func(a, b ProcessMemory) int {
		return cmp.Or(cmp.Compare(b.RSSBytes, a.RSSBytes), strings.Compare(a.Name, b.Name))
	})
	out.Processes = ps[:min(memoryConsumersTop, len(ps))]

	if out.Host != nil || len(out.Containers) > 0 || len(out.Processes) > 0 {
		out.State = MemoryConsumersOK
	}
	return out
}

// latestRun keeps the items from the newest collection run. metric_latest
// keeps a series until it ages out of the window, so without this a
// container removed a minute ago, or a process no longer in the top N,
// would still be listed with its last value.
func latestRun[T any](items []T, at func(T) time.Time) []T {
	var newest time.Time
	for _, it := range items {
		if t := at(it); t.After(newest) {
			newest = t
		}
	}
	return slices.DeleteFunc(items, func(it T) bool { return !sameRun(newest, at(it)) })
}

func sameRun(a, b time.Time) bool { return a.Sub(b).Abs() <= memoryBatchSkew }

func floatPtr(v float64) *float64 { return &v }
