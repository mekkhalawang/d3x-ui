package service

import (
	"encoding/json"
	"net"
	"strconv"
	"strings"
	"testing"

	"github.com/mekkhalawang/d3x-ui/v3/internal/util/json_util"
	"github.com/mekkhalawang/d3x-ui/v3/internal/xray"
)

func TestOverrideValue(t *testing.T) {
	cases := []struct {
		name   string
		stored string
		from   string
		want   string
	}{
		{"unset", "", "62789", ""},
		{"match", "62789|23456", "62789", "23456"},
		{"template edited since", "62789|23456", "63000", ""},
		{"malformed", "23456", "62789", ""},
		{"empty chosen", "62789|", "62789", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := overrideValue(c.stored, c.from); got != c.want {
				t.Fatalf("overrideValue(%q, %q) = %q, want %q", c.stored, c.from, got, c.want)
			}
		})
	}
}

func TestResolveLoopbackPortKeepsFreePort(t *testing.T) {
	saved := map[string]string{}
	env := loopbackEnv{
		taken: func(string) bool { return false },
		load:  func(string) string { return "" },
		save:  func(key, value string) { saved[key] = value },
	}
	if got := resolveLoopbackPort(env, settingXrayAPIPortOverride, "62789", map[int]struct{}{}); got != 62789 {
		t.Fatalf("free port must stay, got %d", got)
	}
	if len(saved) != 0 {
		t.Fatalf("nothing should be persisted for a free port, got %v", saved)
	}
}

func TestResolveLoopbackPortMovesOffTakenPort(t *testing.T) {
	saved := map[string]string{}
	env := loopbackEnv{
		taken: func(addr string) bool { return strings.HasSuffix(addr, ":62789") },
		load:  func(string) string { return "" },
		save:  func(key, value string) { saved[key] = value },
	}
	got := resolveLoopbackPort(env, settingXrayAPIPortOverride, "62789", map[int]struct{}{})
	if got == 62789 || got == 0 {
		t.Fatalf("taken port must be replaced, got %d", got)
	}
	if got < loopbackPortFloor || got > loopbackPortCeiling {
		t.Fatalf("picked port %d outside %d..%d", got, loopbackPortFloor, loopbackPortCeiling)
	}
	if want := overrideRecord("62789", strconv.Itoa(got)); saved[settingXrayAPIPortOverride] != want {
		t.Fatalf("persisted override = %q, want %q", saved[settingXrayAPIPortOverride], want)
	}
}

func TestPickLoopbackPortSkipsUsedAndTakenPorts(t *testing.T) {
	env := loopbackEnv{taken: func(addr string) bool {
		_, port, _ := net.SplitHostPort(addr)
		value, _ := strconv.Atoi(port)
		return value%2 == 0 // only odd ports are free
	}}
	port, ok := pickLoopbackPort(env, map[int]struct{}{})
	if !ok {
		t.Fatal("a free odd port must be found")
	}
	if port%2 == 0 {
		t.Fatalf("picked a taken port: %d", port)
	}
	if port < loopbackPortFloor || port > loopbackPortCeiling {
		t.Fatalf("picked port %d outside %d..%d", port, loopbackPortFloor, loopbackPortCeiling)
	}

	everyPortUsed := map[int]struct{}{}
	for p := loopbackPortFloor; p <= loopbackPortCeiling; p++ {
		everyPortUsed[p] = struct{}{}
	}
	if _, ok := pickLoopbackPort(env, everyPortUsed); ok {
		t.Fatal("a port this config already binds must never be picked")
	}
}

func TestResolveLoopbackPortKeepsTemplateWhenNothingIsFree(t *testing.T) {
	env := loopbackEnv{
		taken: func(string) bool { return true },
		load:  func(string) string { return "" },
		save:  func(string, string) { t.Fatal("nothing free means nothing to persist") },
	}
	if got := resolveLoopbackPort(env, settingXrayAPIPortOverride, "62789", map[int]struct{}{}); got != 62789 {
		t.Fatalf("got %d, want the template port 62789", got)
	}
}

func TestResolveLoopbackPortReusesStoredOverride(t *testing.T) {
	env := loopbackEnv{
		taken: func(string) bool { return false },
		load:  func(string) string { return overrideRecord("62789", "23456") },
		save:  func(string, string) { t.Fatal("a remembered port must not be re-persisted") },
	}
	if got := resolveLoopbackPort(env, settingXrayAPIPortOverride, "62789", map[int]struct{}{}); got != 23456 {
		t.Fatalf("remembered port must win, got %d", got)
	}
	// A template edit retires the override it was made for.
	if got := resolveLoopbackPort(env, settingXrayAPIPortOverride, "63000", map[int]struct{}{}); got != 63000 {
		t.Fatalf("override made for another template port must be ignored, got %d", got)
	}
}

func TestResolveLoopbackPortKeepsOwnCorePort(t *testing.T) {
	env := loopbackEnv{
		ownCoreRunning: true,
		taken:          func(string) bool { return true },
		load:           func(string) string { return "" },
		save:           func(string, string) { t.Fatal("our own running core must never trigger a remap") },
	}
	if got := resolveLoopbackPort(env, settingXrayAPIPortOverride, "62789", map[int]struct{}{}); got != 62789 {
		t.Fatalf("got %d, want 62789", got)
	}
}

func TestResolveMetricsListen(t *testing.T) {
	raw := json_util.RawMessage(`{"listen":"127.0.0.1:11111","tag":"metrics_out"}`)

	saved := map[string]string{}
	env := loopbackEnv{
		taken: func(addr string) bool { return addr == "127.0.0.1:11111" },
		load:  func(string) string { return "" },
		save:  func(key, value string) { saved[key] = value },
	}
	moved := resolveMetricsListen(env, raw, map[int]struct{}{})
	var parsed map[string]any
	if err := json.Unmarshal(moved, &parsed); err != nil {
		t.Fatalf("rewritten metrics block is not JSON: %v", err)
	}
	listen, _ := parsed["listen"].(string)
	if listen == "127.0.0.1:11111" || listen == "" {
		t.Fatalf("taken metrics endpoint must move, got %q", listen)
	}
	if !strings.HasPrefix(listen, "127.0.0.1:") {
		t.Fatalf("host must be preserved, got %q", listen)
	}
	if parsed["tag"] != "metrics_out" {
		t.Fatalf("other keys must survive, got %v", parsed)
	}
	if saved[settingXrayMetricsListenOverride] != overrideRecord("127.0.0.1:11111", listen) {
		t.Fatalf("override record = %q", saved[settingXrayMetricsListenOverride])
	}

	free := loopbackEnv{
		taken: func(string) bool { return false },
		load:  func(string) string { return "" },
		save:  func(string, string) { t.Fatal("a free endpoint must not be persisted") },
	}
	if got := resolveMetricsListen(free, raw, map[int]struct{}{}); string(got) != string(raw) {
		t.Fatalf("free metrics block must stay byte-identical, got %s", got)
	}
}

func TestApplyLoopbackPortOverridesMovesBothListeners(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("occupy a port: %v", err)
	}
	defer occupied.Close()
	port := occupied.Addr().(*net.TCPAddr).Port

	cfg := &xray.Config{
		InboundConfigs: []xray.InboundConfig{{
			Listen:   json_util.RawMessage(`"127.0.0.1"`),
			Port:     port,
			Protocol: "tunnel",
			Tag:      "api",
		}},
		Metrics: json_util.RawMessage(`{"listen":"127.0.0.1:` + strconv.Itoa(port) + `","tag":"metrics_out"}`),
	}
	applyLoopbackPortOverrides(cfg)

	if cfg.InboundConfigs[0].Port == port || cfg.InboundConfigs[0].Port == 0 {
		t.Fatalf("api inbound must move off the occupied port, got %d", cfg.InboundConfigs[0].Port)
	}
	var metrics map[string]any
	if err := json.Unmarshal(cfg.Metrics, &metrics); err != nil {
		t.Fatalf("metrics block is not JSON: %v", err)
	}
	if listen, _ := metrics["listen"].(string); listen == "127.0.0.1:"+strconv.Itoa(port) {
		t.Fatalf("metrics endpoint must move off the occupied port, got %q", listen)
	}
	if cfg.InboundConfigs[0].Port < loopbackPortFloor || cfg.InboundConfigs[0].Port > loopbackPortCeiling {
		t.Fatalf("api port %d outside the panel's range", cfg.InboundConfigs[0].Port)
	}
}
