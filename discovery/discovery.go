package discovery

import (
	"container/heap"
	"context"
	"encoding/hex"
	"errors"
	"math/rand"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/golang/glog"
	"github.com/livepeer/go-livepeer/clog"
	"github.com/livepeer/go-livepeer/common"
	"github.com/livepeer/go-livepeer/core"
	"github.com/livepeer/go-livepeer/monitor"
	"github.com/livepeer/go-livepeer/monitor/frameworks"
	"github.com/livepeer/go-livepeer/net"
	"github.com/livepeer/go-livepeer/server"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	fwpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

var getOrchestratorTimeoutLoop = 3 * time.Second
var maxGetOrchestratorCutoffTimeout = 6 * time.Second

// TODO remove this hack and use orchestratorPool.getOrchInfo
var serverGetOrchInfo = server.GetOrchestratorInfo

// OrchestratorPoolConfig groups options used to construct an orchestratorPool.
type OrchestratorPoolConfig struct {
	Broadcaster         common.Broadcaster
	URIs                []*url.URL
	Pred                func(*net.OrchestratorInfo) bool
	Score               float32
	OrchBlacklist       []string
	DiscoveryTimeout    time.Duration
	IgnoreCapacityCheck bool

	// Limits the number of additional nodes an orchestrator
	// can advertise within the GetOrchestratorInfo response.
	// Default 0.
	ExtraNodes int
}

type orchestratorPool struct {
	infos               []common.OrchestratorLocalInfo
	pred                func(info *net.OrchestratorInfo) bool
	bcast               common.Broadcaster
	orchBlacklist       []string
	discoveryTimeout    time.Duration
	ignoreCapacityCheck bool
	node                core.LivepeerNode
	extraNodes          int
	getOrchInfo         getOrchInfoFunc
}

func NewOrchestratorPool(bcast common.Broadcaster, uris []*url.URL, score float32, orchBlacklist []string, discoveryTimeout time.Duration) *orchestratorPool {
	pool, err := NewOrchestratorPoolWithConfig(OrchestratorPoolConfig{
		Broadcaster:      bcast,
		URIs:             uris,
		Score:            score,
		OrchBlacklist:    orchBlacklist,
		DiscoveryTimeout: discoveryTimeout,
		ExtraNodes:       bcast.ExtraNodes(),
	})
	if err != nil {
		glog.Error(err.Error())
		return &orchestratorPool{}
	}
	return pool
}

func NewOrchestratorPoolWithPred(bcast common.Broadcaster, addresses []*url.URL,
	pred func(*net.OrchestratorInfo) bool, score float32, orchBlacklist []string, discoveryTimeout time.Duration) *orchestratorPool {
	pool, err := NewOrchestratorPoolWithConfig(OrchestratorPoolConfig{
		Broadcaster:      bcast,
		URIs:             addresses,
		Pred:             pred,
		Score:            score,
		OrchBlacklist:    orchBlacklist,
		DiscoveryTimeout: discoveryTimeout,
		ExtraNodes:       bcast.ExtraNodes(),
	})
	if err != nil {
		glog.Error(err.Error())
		return &orchestratorPool{}
	}
	return pool
}

func NewOrchestratorPoolWithConfig(cfg OrchestratorPoolConfig) (*orchestratorPool, error) {
	if len(cfg.URIs) == 0 {
		return nil, errors.New("orchestrator pool config must contain at least one URI")
	}

	infos := make([]common.OrchestratorLocalInfo, 0, len(cfg.URIs))
	for _, uri := range cfg.URIs {
		infos = append(infos, common.OrchestratorLocalInfo{URL: uri, Score: cfg.Score})
	}

	return &orchestratorPool{
		infos:               infos,
		pred:                cfg.Pred,
		bcast:               cfg.Broadcaster,
		orchBlacklist:       cfg.OrchBlacklist,
		discoveryTimeout:    cfg.DiscoveryTimeout,
		ignoreCapacityCheck: cfg.IgnoreCapacityCheck,
		extraNodes:          cfg.ExtraNodes,
		getOrchInfo:         serverGetOrchInfo,
	}, nil
}

func (o *orchestratorPool) GetInfos() []common.OrchestratorLocalInfo {
	return o.infos
}

func (o *orchestratorPool) GetOrchestrators(ctx context.Context, numOrchestrators int, suspender common.Suspender, caps common.CapabilityComparator,
	scorePred common.ScorePred) (common.OrchestratorDescriptors, error) {

	var seenMu sync.Mutex
	nodesPerOrch := o.extraNodes
	seen := make(map[string]bool, len(o.infos)*nodesPerOrch)
	linfos := make([]*common.OrchestratorLocalInfo, 0, len(o.infos))
	for i, _ := range o.infos {
		if scorePred(o.infos[i].Score) {
			linfos = append(linfos, &o.infos[i])
			seen[o.infos[i].URL.String()] = true
		}
	}

	numAvailableOrchs := len(linfos)
	maxOrchNodes := numAvailableOrchs * (nodesPerOrch + 1)
	numOrchestrators = min(maxOrchNodes, numOrchestrators)

	if numOrchestrators < 0 {
		return common.OrchestratorDescriptors{}, nil
	}

	// The following allows us to avoid capability check for jobs that only
	// depend on "legacy" features, since older orchestrators support these
	// features without capability discovery. This enables interop between
	// older orchestrators and newer orchestrators as long as the job only
	// requires the legacy feature set.
	//
	// When / if it's justified to completely break interop with older
	// orchestrators, then we can probably remove this check and work with
	// the assumption that all orchestrators support capability discovery.
	legacyCapsOnly := caps.LegacyOnly()

	// An entry may name the registered address or the wallet a node runs with.
	isBlacklisted := func(info *net.OrchestratorInfo) bool {
		registered, node := hex.EncodeToString(info.RegisteredAddress()), hex.EncodeToString(info.Address)
		for _, blacklisted := range o.orchBlacklist {
			if entry := strings.TrimPrefix(blacklisted, "0x"); entry == registered || entry == node {
				return true
			}
		}
		return false
	}

	isCompatible := func(info *net.OrchestratorInfo) bool {
		if o.pred != nil && !o.pred(info) {
			return false
		}
		// Legacy features already have support on the orchestrator.
		// Capabilities can be omitted in this case for older orchestrators.
		// Otherwise, capabilities are required to be present.
		if info.Capabilities == nil {
			if legacyCapsOnly {
				return true
			}
			return false
		}
		return caps.CompatibleWith(info.Capabilities)
	}
	// Pre-declare for recursion
	var getOrchInfo func(ctx context.Context, od common.OrchestratorDescriptor, level int, infoCh chan common.OrchestratorDescriptor, errCh chan error, allOrchInfoCh chan common.OrchestratorDescriptor)

	getOrchInfo = func(ctx context.Context, od common.OrchestratorDescriptor, level int, infoCh chan common.OrchestratorDescriptor, errCh chan error, allOrchInfoCh chan common.OrchestratorDescriptor) {
		ctx, info, latency, err := getOrchInfoAttempt(ctx, o.getOrchInfo, o.bcast, od.LocalInfo.URL, od.LocalInfo.TargetIP, server.GetOrchestratorInfoParams{
			Caps:                caps.ToNetCapabilities(),
			IgnoreCapacityCheck: o.ignoreCapacityCheck,
		})
		clog.V(common.DEBUG).Infof(ctx, "Received GetOrchInfo RPC Response from uri=%v, latency=%v", od.LocalInfo.URL, latency)
		doingWork := info != nil && info.Transcoder != ""

		// FrameWorks gateway telemetry: emit per-attempt discovery observation
		// (success or failure) and, on success, per-instance state. This is
		// the result/error boundary of the per-orch RPC; emitting here means
		// failed dials are durable in periscope.orchestrator_discovery_samples
		// instead of being lost in the success-only `discovery_results` rollup.
		// No-op when running outside FrameWorks.
		if frameworks.Enabled() {
			emitFrameworksDiscovery(ctx, od, info, err, latency)
		}
		orchDescr := common.OrchestratorDescriptor{
			LocalInfo: &common.OrchestratorLocalInfo{
				URL:      od.LocalInfo.URL,
				Score:    od.LocalInfo.Score,
				Latency:  &latency,
				TargetIP: od.LocalInfo.TargetIP,
			},
			RemoteInfo: info,
		}
		if doingWork {
			allOrchInfoCh <- orchDescr
		}

		// discover newly advertised nodes. only recurse the first level for now.
		if level == 0 && info != nil && len(info.Nodes) > 0 {
			for i, inst := range info.Nodes {
				if i >= nodesPerOrch {
					break
				}
				seenMu.Lock()
				alreadySeen := seen[inst]
				if !alreadySeen {
					seen[inst] = true
				}
				seenMu.Unlock()
				if alreadySeen {
					continue
				}
				// haven't seen this one yet so lets continue
				u, err := url.Parse(inst)
				if err != nil {
					clog.Info(ctx, "Invalid node URL", "orch", od.LocalInfo.URL, "node", inst)
					continue
				}
				newOd := common.OrchestratorDescriptor{
					LocalInfo: &common.OrchestratorLocalInfo{URL: u, Score: od.LocalInfo.Score},
				}
				go getOrchInfo(ctx, newOd, level+1, infoCh, errCh, allOrchInfoCh)
			}
		}

		blacklisted := info != nil && isBlacklisted(info)
		compatible := err == nil && info != nil && !blacklisted && isCompatible(info)
		if frameworks.Enabled() {
			reason := "admitted"
			disposition := "accepted"
			if err != nil {
				reason = classifyDiscoveryError(err)
				disposition = "rejected"
			} else if !doingWork {
				reason = "no_transcoder"
				disposition = "rejected"
			} else if blacklisted {
				reason = "blacklisted"
				disposition = "rejected"
			} else if !compatible {
				reason = "incompatible"
				disposition = "rejected"
			}
			address := knownOrchAddr(od, info)
			frameworks.EmitDecision(ctx, &fwpb.OrchestratorCandidateDecision{OrchAddr: address, OrchUrl: od.LocalInfo.URL.String(), ResolvedIp: frameworks.RemoteIP(ctx), Stage: "admission", Disposition: disposition, Reason: reason, Workload: "transcoding", ElapsedMs: uint32(latency.Milliseconds()), RuleVersion: "gateway-v1"})
		}
		if err == nil && !blacklisted && compatible && doingWork {
			infoCh <- orchDescr
			return
		}

		clog.V(common.DEBUG).Infof(ctx, "Discovery unsuccessful for orchestrator %s, err=%v", od.LocalInfo.URL.String(), err)
		if err != nil && !errors.Is(err, context.Canceled) {
			if monitor.Enabled {
				monitor.LogDiscoveryError(ctx, od.LocalInfo.URL.String(), err.Error())
			}
		}
		errCh <- err
	}

	var ods common.OrchestratorDescriptors
	suspendedInfos := newSuspensionQueue()
	timedOut := false
	nbResp := 0
	odCh := make(chan common.OrchestratorDescriptor, maxOrchNodes)
	allOrchDescrCh := make(chan common.OrchestratorDescriptor, maxOrchNodes)
	errCh := make(chan error, maxOrchNodes)

	// Shuffle and create O descriptor
	for _, i := range rand.Perm(numAvailableOrchs) {
		if i >= maxOrchNodes {
			// prevents channel deadlocks when maxOrchNodes < numAvailableOrchs
			break
		}
		go getOrchInfo(ctx, common.OrchestratorDescriptor{linfos[i], nil}, 0, odCh, errCh, allOrchDescrCh)
	}

	// use a timer to time out the entire get info loop below
	cutoffTimer := time.NewTimer(maxGetOrchestratorCutoffTimeout)
	defer cutoffTimer.Stop()

	// try to wait for orchestrators until at least 1 is found (with the exponential backoff timeout)
	timeout := o.discoveryTimeout
	timer := time.NewTimer(timeout)

	// nbResp < maxOrchNodes : responses expected, whether successful or not
	// len(ods) < numOrchestrator: successful responses needed
	for nbResp < maxOrchNodes && len(ods) < numOrchestrators && !timedOut {
		select {
		case od := <-odCh:
			if penalty := suspender.Suspended(od.RemoteInfo.Transcoder); penalty == 0 {
				ods = append(ods, od)
			} else {
				heap.Push(suspendedInfos, &suspension{od.RemoteInfo, &od, penalty})
			}

			nbResp++
		case <-errCh:
			nbResp++
		case <-timer.C:
			if len(ods) > 0 {
				timedOut = true
			}

			// At this point we already waited timeout, so need to wait another timeout to make it the increased 2 * timeout
			timer.Reset(timeout)
			timeout *= 2
			if timeout > maxGetOrchestratorCutoffTimeout {
				timeout = maxGetOrchestratorCutoffTimeout
			}
			clog.V(common.DEBUG).Infof(ctx, "No orchestrators found, increasing discovery timeout to %s", timeout)
		case <-cutoffTimer.C:
			timedOut = true
		}
	}

	// Sort available orchestrators by LocalInfo.Latency ascending.
	sort.SliceStable(ods, func(i, j int) bool {
		li := ods[i].LocalInfo
		lj := ods[j].LocalInfo
		if li == nil || li.Latency == nil {
			// treat as "large" - sort to the end
			return false
		}
		if lj == nil || lj.Latency == nil {
			return true
		}
		return *li.Latency < *lj.Latency
	})

	// consider suspended orchestrators if we have an insufficient number of non-suspended ones
	if len(ods) < numOrchestrators {
		diff := numOrchestrators - len(ods)
		for i := 0; i < diff && suspendedInfos.Len() > 0; i++ {
			od := heap.Pop(suspendedInfos).(*suspension).od
			ods = append(ods, *od)
		}
	}

	if monitor.Enabled && len(ods) > 0 {
		var discoveryResults []map[string]string
		for _, o := range ods {
			discoveryResults = append(discoveryResults, map[string]string{
				"address":    hexutil.Encode(o.RemoteInfo.RegisteredAddress()),
				"url":        o.RemoteInfo.Transcoder,
				"latency_ms": strconv.FormatInt(o.LocalInfo.Latency.Milliseconds(), 10),
			})
		}
		monitor.SendQueueEventAsync("discovery_results", discoveryResults)
	}
	clog.Infof(ctx, "Done fetching orch info orchs=%d/%d responses=%d/%d timedOut=%t",
		len(ods), numOrchestrators, nbResp, maxOrchNodes, timedOut)
	return ods, nil
}

func (o *orchestratorPool) Size() int {
	return len(o.infos)
}

func (o *orchestratorPool) SizeWith(scorePred common.ScorePred) int {
	var size int
	for _, info := range o.infos {
		if scorePred(info.Score) {
			size++
		}
	}
	return size
}

func (o *orchestratorPool) Broadcaster() common.Broadcaster {
	return o.bcast
}

func (o *orchestratorPool) pollOrchestratorInfo(ctx context.Context) {

}

// maxLearnedOrchAddrs bounds learnedOrchAddrs. Its keys are the catalog's
// orchestrator URLs and the nodes they advertise, far fewer than this.
const maxLearnedOrchAddrs = 4096

// learnedOrchAddrs maps an orchestrator URL to the registered address its most recent
// response carried. Both discovery paths build each call's descriptors from
// URLs alone, so this process-wide map is what attributes a later failed call
// against the same URL to the orchestrator's identity.
var learnedOrchAddrs = struct {
	sync.Mutex
	byURL map[string]string
}{byURL: map[string]string{}}

// knownOrchAddr returns the registered orchestrator address for a discovery call: the
// one this response carries (which it also records for the URL), else the
// descriptor's cached response, else the address last learned for the URL.
// It returns "" for an orchestrator that has never answered with an address.
func knownOrchAddr(od common.OrchestratorDescriptor, info *net.OrchestratorInfo) string {
	key := ""
	if od.LocalInfo != nil && od.LocalInfo.URL != nil {
		key = od.LocalInfo.URL.String()
	}
	if registered := info.RegisteredAddress(); len(registered) > 0 {
		addr := hexutil.Encode(registered)
		if key != "" {
			learnedOrchAddrs.Lock()
			if _, ok := learnedOrchAddrs.byURL[key]; ok || len(learnedOrchAddrs.byURL) < maxLearnedOrchAddrs {
				learnedOrchAddrs.byURL[key] = addr
			}
			learnedOrchAddrs.Unlock()
		}
		return addr
	}
	if registered := od.RemoteInfo.RegisteredAddress(); len(registered) > 0 {
		return hexutil.Encode(registered)
	}
	if key == "" {
		return ""
	}
	learnedOrchAddrs.Lock()
	defer learnedOrchAddrs.Unlock()
	return learnedOrchAddrs.byURL[key]
}

// discoveryOrchAddr is the resource a discovery observation is reported
// under: the known address, or the URL-derived "url:<host>" key only for an
// orchestrator that has never answered this gateway with an address.
func discoveryOrchAddr(od common.OrchestratorDescriptor, info *net.OrchestratorInfo) string {
	if addr := knownOrchAddr(od, info); addr != "" {
		return addr
	}
	if od.LocalInfo == nil || od.LocalInfo.URL == nil {
		return ""
	}
	return "url:" + od.LocalInfo.URL.Host
}

type getOrchInfoFunc func(context.Context, common.Broadcaster, *url.URL, server.GetOrchestratorInfoParams) (*net.OrchestratorInfo, error)

// getOrchInfoAttempt runs one GetOrchestratorInfo RPC under its own socket
// attribution. The returned context carries the IP the RPC connected to, which
// emitFrameworksDiscovery needs to attribute discovery and per-instance state.
func getOrchInfoAttempt(ctx context.Context, rpc getOrchInfoFunc, bcast common.Broadcaster, uri *url.URL, targetIP string, params server.GetOrchestratorInfoParams) (context.Context, *net.OrchestratorInfo, time.Duration, error) {
	ctx = frameworks.WithAttempt(ctx, targetIP)
	start := time.Now()
	info, err := rpc(ctx, bcast, uri, params)
	return ctx, info, time.Since(start), err
}

// emitFrameworksDiscovery sends per-attempt discovery + per-instance state
// events to FrameWorks Decklog. Called from getOrchInfo at the result/error
// boundary so failed dials are durable. ctx must be the attempt context
// returned by getOrchInfoAttempt; without it no resolved IP is known and
// analytics ingest drops the state update. The state emission is per-instance
// (resolved IP) — pricing/capabilities/hardware can legitimately differ
// across instances of the same orch's load-balanced pool, so the receiving
// table keys per IP, not per orch_addr. See
// docs/architecture/orchestrator-visibility.md (in the monorepo).
func emitFrameworksDiscovery(ctx context.Context, od common.OrchestratorDescriptor, info *net.OrchestratorInfo, err error, latency time.Duration) {
	if od.LocalInfo == nil || od.LocalInfo.URL == nil {
		return
	}
	urlStr := od.LocalInfo.URL.String()

	orchAddr := discoveryOrchAddr(od, info)

	reachable := err == nil && info != nil && info.Transcoder != ""
	failureKind := ""
	failureReason := ""
	if err != nil {
		failureReason = err.Error()
		failureKind = classifyDiscoveryError(err)
	} else if !reachable {
		failureKind = "no_transcoder"
		failureReason = "orchestrator returned empty transcoder URI"
	}

	frameworks.EmitDiscoveryObserved(
		ctx,
		orchAddr,
		urlStr,
		"", // advertisedNodeURL: filled at the top-level loop, not per-attempt
		latency,
		reachable,
		false, // Eligibility is recorded separately after the gateway policy checks.
		od.LocalInfo.Score,
		failureReason,
		failureKind,
	)

	// Successful response → per-instance state event (price/capabilities/
	// hardware as observed from THIS instance behind the orch's DNS).
	if reachable {
		state := &fwpb.OrchestratorStateUpdate{
			OrchAddr:           orchAddr,
			CanonicalUrl:       info.Transcoder,
			AdvertisedNodeUrls: append([]string(nil), info.Nodes...),
			Source:             "gateway_pool",
		}
		if info.Capabilities != nil {
			// Upstream caps is bitmask + version; we don't have the human-friendly
			// names handy here. Encode the raw bitmask as a single-element
			// "caps_v<version>:<hex>" string so downstream consumers can decode it.
			state.Capabilities = capabilitiesToStrings(info.Capabilities)
		}
		if info.PriceInfo != nil {
			state.PricePerUnit = info.PriceInfo.PricePerUnit
			state.PixelsPerUnit = info.PriceInfo.PixelsPerUnit
			state.PriceKnown = info.PriceInfo.PixelsPerUnit > 0
			state.PriceCurrency = "wei"
			state.PriceUnit = "pixel"
		}
		if len(info.CapabilitiesPrices) > 0 {
			state.CapabilityPriceEntries = capabilityPriceEntries(info.CapabilitiesPrices)
		}
		if len(info.Hardware) > 0 {
			state.Hardware = hardwareSummary(info.Hardware)
		}
		frameworks.EmitStateUpdate(ctx, orchAddr, urlStr, state)
	}
}

// classifyDiscoveryError maps a getOrchInfo error to a low-cardinality
// failure_kind for periscope rollups. Coarse on purpose — fine-grained
// classification is the caller's job via failure_reason.
func classifyDiscoveryError(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.ToLower(err.Error())
	// Livepeer also returns these admission errors as gRPC Unknown.
	switch {
	case strings.Contains(msg, "insufficient sender reserve"):
		return "observer_payment"
	case strings.Contains(msg, "orchestrator req sig check failed"), strings.Contains(msg, "authentication failed"):
		return "authentication"
	case strings.Contains(msg, "orchestrator is at capacity"):
		return "capacity"
	case errors.Is(err, context.Canceled):
		return "canceled"
	}
	switch status.Code(err) {
	case codes.Unauthenticated, codes.PermissionDenied:
		return "authentication"
	case codes.ResourceExhausted:
		return "capacity"
	case codes.Canceled:
		return "canceled"
	}
	switch {
	case strings.Contains(msg, "context deadline exceeded"), strings.Contains(msg, "timeout"):
		return "timeout"
	case strings.Contains(msg, "no such host"), strings.Contains(msg, "dns"):
		return "dns"
	case strings.Contains(msg, "connection refused"), strings.Contains(msg, "connect:"):
		return "tcp"
	case strings.Contains(msg, "rpc"), strings.Contains(msg, "grpc"):
		return "rpc"
	case strings.Contains(msg, "context canceled"):
		return "canceled"
	default:
		return "other"
	}
}

func capabilitiesToStrings(caps *net.Capabilities) []string {
	if caps == nil {
		return nil
	}
	out := make([]string, 0, len(caps.Bitstring))
	for _, b := range caps.Bitstring {
		out = append(out, strconv.FormatUint(b, 16))
	}
	return out
}

func capabilityPriceEntries(prices []*net.PriceInfo) []*fwpb.OrchestratorCapabilityPriceEntry {
	if len(prices) == 0 {
		return nil
	}
	out := make([]*fwpb.OrchestratorCapabilityPriceEntry, 0, len(prices))
	for i, p := range prices {
		if p == nil {
			continue
		}
		// Upstream PriceInfo doesn't carry a capability id at this layer.
		// Preserve position so consumers can correlate against the orch's
		// capabilities array; capability name stays empty until upstream
		// surfaces it.
		out = append(out, &fwpb.OrchestratorCapabilityPriceEntry{
			Position:      uint32(i),
			PricePerUnit:  p.PricePerUnit,
			PixelsPerUnit: p.PixelsPerUnit,
		})
	}
	return out
}

func hardwareSummary(hw []*net.HardwareInformation) string {
	if len(hw) == 0 {
		return ""
	}
	parts := make([]string, 0, len(hw))
	for _, h := range hw {
		if h == nil {
			continue
		}
		parts = append(parts, h.Pipeline+"="+h.ModelId)
	}
	return strings.Join(parts, ",")
}
