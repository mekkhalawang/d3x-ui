package service

import (
	"encoding/json"
	mrand "math/rand/v2"
	"net"
	"strconv"
	"strings"
	"sync"

	"github.com/mekkhalawang/d3x-ui/v3/internal/database"
	"github.com/mekkhalawang/d3x-ui/v3/internal/logger"
	"github.com/mekkhalawang/d3x-ui/v3/internal/util/json_util"
	"github.com/mekkhalawang/d3x-ui/v3/internal/xray"
)

// Stock 3x-ui and X-Panel seed the same loopback listeners into their Xray
// template as this panel does: the metrics endpoint (127.0.0.1:11111) and the
// gRPC API inbound (tag "api", 127.0.0.1:62789). Running two panels on one host
// therefore breaks in two different ways:
//
//   - metrics — the second core dies with "bind: address already in use";
//   - API — the tunnel inbound binds with SO_REUSEPORT, so both cores hold
//     62789 at once and the kernel load-balances this panel's own gRPC calls
//     onto a core it does not own (stats from the other panel, user edits
//     applied to the other core).
//
// Both are avoided the same way: when something outside this panel already
// holds one of those ports, we move our listener to a random free port and
// remember the choice, so the two panels run side by side.

const (
	settingXrayAPIPortOverride       = "xrayApiPortOverride"
	settingXrayMetricsListenOverride = "xrayMetricsListenOverride"

	// loopbackPortFloor..loopbackPortCeiling keeps a picked port clear of the
	// ranges the panel reserves for itself (API 62789, node egress 62800..63800,
	// AmneziaWG relays 65101..65535) and of the kernel's ephemeral range, so a
	// later outbound connection cannot take it away from the core.
	loopbackPortFloor   = 20000
	loopbackPortCeiling = 31999

	// overrideSep splits a stored override into "<template value>|<chosen value>",
	// which lets a template edit silently retire the override it was made for.
	overrideSep = "|"
)

// loopbackOverrides serialises the read-probe-persist cycle of a remap.
var loopbackOverrides sync.Mutex

// loopbackEnv is what a remap runs against; injectable so the logic is testable
// without a database or a real socket.
type loopbackEnv struct {
	// ownCoreRunning reports whether this panel's core currently holds its own
	// loopback listeners. While it does, whatever binds them is ours and no
	// probe is meaningful.
	ownCoreRunning bool
	// taken reports whether addr is already bound by some process.
	taken func(addr string) bool
	// load returns the stored override record for key, "" when unset.
	load func(key string) string
	// save persists the override record for key.
	save func(key, value string)
}

// applyLoopbackPortOverrides moves this panel's own loopback listeners (the
// Xray API inbound and the metrics endpoint) off ports another process holds.
func applyLoopbackPortOverrides(cfg *xray.Config) {
	if cfg == nil {
		return
	}

	loopbackOverrides.Lock()
	defer loopbackOverrides.Unlock()

	process := currentXrayProcess()
	env := loopbackEnv{
		ownCoreRunning: process != nil && process.IsRunning(),
		taken:          addrInUse,
		load:           storedLoopbackOverride,
		save:           persistLoopbackOverride,
	}

	used := make(map[int]struct{}, len(cfg.InboundConfigs)+1)
	for i := range cfg.InboundConfigs {
		if cfg.InboundConfigs[i].Port > 0 {
			used[cfg.InboundConfigs[i].Port] = struct{}{}
		}
	}

	for i := range cfg.InboundConfigs {
		inbound := &cfg.InboundConfigs[i]
		if inbound.Tag != "api" || inbound.Port <= 0 {
			continue
		}
		port := resolveLoopbackPort(env, settingXrayAPIPortOverride, strconv.Itoa(inbound.Port), used)
		if port != inbound.Port {
			logger.Warningf("xray API inbound port %d is already in use by another process (another panel?); this panel's core will use %d", inbound.Port, port)
			inbound.Port = port
		}
		used[inbound.Port] = struct{}{}
	}

	cfg.Metrics = resolveMetricsListen(env, cfg.Metrics, used)
}

// resolveLoopbackPort returns the port this panel's core should bind for a
// loopback listener declared as templateValue: the remembered one while it
// still answers to that template value, or a fresh random one when the port is
// held by a process that is not ours.
func resolveLoopbackPort(env loopbackEnv, key, templateValue string, used map[int]struct{}) int {
	port := atoiOrZero(templateValue)
	if port <= 0 {
		return 0
	}
	if remapped := overrideValue(env.load(key), templateValue); remapped != "" {
		if p := atoiOrZero(remapped); p > 0 {
			port = p
		}
	}
	if env.ownCoreRunning || !env.taken(net.JoinHostPort("127.0.0.1", strconv.Itoa(port))) {
		return port
	}
	picked, ok := pickLoopbackPort(env, used)
	if !ok {
		logger.Warningf("xray loopback port %d is in use by another process and no free port was found; keeping it", port)
		return port
	}
	env.save(key, overrideRecord(templateValue, strconv.Itoa(picked)))
	return picked
}

// resolveMetricsListen rewrites the metrics block's listen address when another
// process holds it, leaving every other key of the block untouched.
func resolveMetricsListen(env loopbackEnv, raw json_util.RawMessage, used map[int]struct{}) json_util.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	var metrics map[string]any
	if json.Unmarshal(raw, &metrics) != nil {
		return raw
	}
	listen, _ := metrics["listen"].(string)
	listen = strings.TrimSpace(listen)
	if listen == "" {
		return raw
	}
	host, portText, err := net.SplitHostPort(listen)
	if err != nil || atoiOrZero(portText) <= 0 {
		return raw
	}

	effective := listen
	if remapped := overrideValue(env.load(settingXrayMetricsListenOverride), listen); remapped != "" {
		effective = remapped
	}
	if !env.ownCoreRunning && env.taken(effective) {
		if picked, ok := pickLoopbackPort(env, used); ok {
			effective = net.JoinHostPort(host, strconv.Itoa(picked))
			logger.Warningf("xray metrics endpoint %s is already in use by another process (another panel?); this panel's core will use %s", listen, effective)
			env.save(settingXrayMetricsListenOverride, overrideRecord(listen, effective))
		} else {
			logger.Warningf("xray metrics endpoint %s is in use by another process and no free port was found; keeping it", listen)
		}
	}
	if effective == listen {
		return raw
	}
	metrics["listen"] = effective
	rewritten, err := json.Marshal(metrics)
	if err != nil {
		return raw
	}
	return json_util.RawMessage(rewritten)
}

// pickLoopbackPort returns a random free port in the panel's own range, skipping
// the ports this config already binds.
func pickLoopbackPort(env loopbackEnv, used map[int]struct{}) (int, bool) {
	for range 64 {
		port := loopbackPortFloor + mrand.IntN(loopbackPortCeiling-loopbackPortFloor+1)
		if _, clash := used[port]; clash {
			continue
		}
		if env.taken(net.JoinHostPort("127.0.0.1", strconv.Itoa(port))) {
			continue
		}
		return port, true
	}
	return 0, false
}

// addrInUse reports whether something already listens on addr.
func addrInUse(addr string) bool {
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return true
	}
	_ = listener.Close()
	return false
}

// overrideValue returns the replacement stored for from, or "" when nothing was
// stored or the record was made for a template value that has since changed.
func overrideValue(stored, from string) string {
	if stored == "" {
		return ""
	}
	sep := strings.Index(stored, overrideSep)
	if sep < 0 || stored[:sep] != from {
		return ""
	}
	return stored[sep+1:]
}

func overrideRecord(from, to string) string {
	return from + overrideSep + to
}

func atoiOrZero(text string) int {
	value, err := strconv.Atoi(strings.TrimSpace(text))
	if err != nil {
		return 0
	}
	return value
}

// storedLoopbackOverride reads an override record; a missing key, an
// uninitialised database or a read error all mean "no override".
func storedLoopbackOverride(key string) string {
	if database.GetDB() == nil {
		return ""
	}
	value, err := (&SettingService{}).getString(key)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(value)
}

func persistLoopbackOverride(key, value string) {
	if database.GetDB() == nil {
		return
	}
	if err := (&SettingService{}).setString(key, value); err != nil {
		logger.Warning("failed to persist", key, "override:", err)
	}
}

// effectiveXrayAPIPort returns the port this panel's core binds for its gRPC
// API, after any remap away from a port another process holds.
func effectiveXrayAPIPort(templatePort int) int {
	if templatePort <= 0 {
		return templatePort
	}
	remapped := overrideValue(storedLoopbackOverride(settingXrayAPIPortOverride), strconv.Itoa(templatePort))
	if p := atoiOrZero(remapped); p > 0 {
		return p
	}
	return templatePort
}

// effectiveMetricsListen returns the metrics endpoint this panel's core serves,
// after any remap away from an address another process holds.
func effectiveMetricsListen(templateListen string) string {
	templateListen = strings.TrimSpace(templateListen)
	if templateListen == "" {
		return ""
	}
	if remapped := overrideValue(storedLoopbackOverride(settingXrayMetricsListenOverride), templateListen); remapped != "" {
		return remapped
	}
	return templateListen
}
