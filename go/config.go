// SPDX-License-Identifier: MIT
package geyserlite

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// renderConfig writes a Geyser config.yml into workdir based on opts.
//
// The flow is: parse a baseline YAML → fold the typed [Options] knobs
// (Listen, Upstream, AuthType, MOTD) onto it → deep-merge
// [Options.ConfigOverrides] last → marshal back to YAML. That makes
// the typed knobs the easy path while leaving every Geyser config
// option reachable through ConfigOverrides for the long-tail of
// settings the typed surface doesn't model.
//
// Geyser standalone reads config.yml from cwd; the runner sets cwd to
// workdir before launch.
func renderConfig(workdir string, opts Options) error {
	cfg, err := buildConfigMap(opts)
	if err != nil {
		return err
	}
	out, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("geyserlite: marshal config: %w", err)
	}
	path := filepath.Join(workdir, "config.yml")
	if err := os.WriteFile(path, out, 0o600); err != nil {
		return fmt.Errorf("geyserlite: write config.yml: %w", err)
	}
	return nil
}

// buildConfigMap is renderConfig's pure-data half. Exposed so tests
// can assert the merge result without writing files.
func buildConfigMap(opts Options) (map[string]any, error) {
	var cfg map[string]any
	if err := yaml.Unmarshal([]byte(baselineConfigYAML), &cfg); err != nil {
		return nil, fmt.Errorf("geyserlite: parse baseline config: %w", err)
	}

	listenAddr, listenPort := splitHostPort(opts.Listen, "0.0.0.0", 19132)
	upstreamAddr, upstreamPort := splitHostPort(opts.Upstream, "127.0.0.1", 25565)

	mergeMap(cfg, map[string]any{
		"bedrock": map[string]any{
			"address":     listenAddr,
			"port":        listenPort,
			"motd1":       defaultStr(opts.MOTD.Line1, "geyserlite"),
			"motd2":       defaultStr(opts.MOTD.Line2, "cross-play"),
			"server-name": defaultStr(opts.MOTD.Line1, "geyserlite"),
		},
		"java": map[string]any{
			"address":          upstreamAddr,
			"port":             upstreamPort,
			"auth-type":        opts.AuthType.String(),
			"forward-hostname": true,
		},
		// The Java-side HAProxy toggle is advanced.java.use-haproxy-protocol in
		// Geyser 2.x (GeyserConfig.AdvancedJavaConfig.useHaproxyProtocol). It is
		// NOT java.use-proxy-protocol: that pre-2.0 key is in no migration path,
		// so Geyser drops it silently and never sends the header, which makes an
		// upstream that requires one close every managed join. Geyser's own v5
		// migration only rewrites the older root key remote.use-proxy-protocol,
		// so render the final path directly instead of relying on a migration.
		"advanced": map[string]any{
			"java": map[string]any{
				"use-haproxy-protocol": opts.AuthType == Floodgate,
			},
		},
	})
	if opts.AuthType == Floodgate {
		cfg["floodgate-key-file"] = "key.bin"
	}

	if len(opts.ConfigOverrides) > 0 {
		mergeMap(cfg, opts.ConfigOverrides)
	}
	applyBedrockTransportDefaults(cfg)
	return cfg, nil
}

// applyBedrockTransportDefaults keeps RakNet served by default.
//
// Geyser 26.70 made "transport: nethernet" the default and removed the
// RakNet-only transport, so a config that leaves "transport" unset silently
// drops the RakNet listener: every Bedrock client that has not moved to
// NetherNet, and the synthetic RakNet probe CI uses as its join gate, then
// time out against a listener that was never bound. GeyserLite served RakNet
// unconditionally before that bump, and Gate and the Fly deployment both pin
// "transport: both" explicitly, so the library default has to match.
//
// With "both", Geyser runs RakNet on "bedrock.port" and NetherNet's WebRTC
// media on a second UDP port, and refuses to start NetherNet when the two
// collide ("webrtc-port" 0 means "reuse the Bedrock port"). Derive the
// second port from the Bedrock port when the config leaves it at 0. An
// explicit transport or webrtc-port always wins.
func applyBedrockTransportDefaults(cfg map[string]any) {
	bedrock, ok := cfg["bedrock"].(map[string]any)
	if !ok {
		return
	}
	transport := strings.ToLower(strings.TrimSpace(scalarString(bedrock["transport"])))
	if transport == "" {
		transport = "both"
		bedrock["transport"] = transport
	}
	if transport != "both" {
		// "nethernet" alone shares the Bedrock UDP port on purpose.
		return
	}
	if port, ok := scalarInt(bedrock["webrtc-port"]); ok && port != 0 {
		return
	}
	port, ok := scalarInt(bedrock["port"])
	if !ok || port <= 0 || port >= 65535 {
		return
	}
	bedrock["webrtc-port"] = port + 1
}

// scalarString renders a merged YAML value as a string. ConfigOverrides carry
// whatever the embedder wrote, so a transport may arrive as any scalar.
func scalarString(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case fmt.Stringer:
		return t.String()
	default:
		return fmt.Sprintf("%v", t)
	}
}

// scalarInt reads a YAML scalar as an int, reporting whether it was numeric.
func scalarInt(v any) (int, bool) {
	switch t := v.(type) {
	case int:
		return t, true
	case int32:
		return int(t), true
	case int64:
		return int(t), true
	case uint64:
		return int(t), true
	case float64:
		return int(t), true
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(t))
		if err != nil {
			return 0, false
		}
		return n, true
	default:
		return 0, false
	}
}

// mergeMap recursively merges src into dst. When both sides have a
// nested map at the same key, recurse; otherwise src wins. Leaves
// untouched keys that src doesn't mention. Mirrors Gate's
// pkg/edition/bedrock/geyser/managed mergeConfigMaps.
func mergeMap(dst, src map[string]any) {
	for k, v := range src {
		if existing, ok := dst[k]; ok {
			if dstMap, ok := existing.(map[string]any); ok {
				if srcMap, ok := v.(map[string]any); ok {
					mergeMap(dstMap, srcMap)
					continue
				}
			}
		}
		dst[k] = v
	}
}

// baselineConfigYAML is the starting point every renderConfig call
// merges on top of. Values here are Geyser-recommended defaults that
// also work for the embedded use case (passthrough off because Gate
// is typically the upstream, debug-mode off, sane perf knobs).
//
// forward-player-ping stays off (upstream Geyser's default): with it on,
// Geyser only answers Java keepalive/ping packets when the Bedrock client
// echoes NetworkStackLatency, so a client that stops echoing (backgrounded
// app, lossy UDP leg) starves the downstream keepalive and the backend
// drops the player with "Timed out" after ~30s. See minekube/geyserlite
// issue t_597d5eef. Opt back in per-instance with
// Options.ConfigOverrides["forward-player-ping"]=true if the tab-list ping
// must reflect real client RTT.
//
// To override anything in here per-instance, use Options.ConfigOverrides.
const baselineConfigYAML = `# Generated by go.minekube.com/geyserlite.
bedrock:
  address: 0.0.0.0
  port: 19132
  # "both" keeps RakNet served next to NetherNet. Geyser 26.70 made
  # "nethernet" the default and removed RakNet-only, which would silently
  # drop every Bedrock client that has not moved to NetherNet. buildConfigMap
  # derives "webrtc-port" (RakNet and NetherNet need separate UDP ports).
  transport: both
  motd1: geyserlite
  motd2: cross-play
  server-name: geyserlite
  compression-level: 6

java:
  address: 127.0.0.1
  port: 25565
  auth-type: floodgate
  forward-hostname: true

advanced:
  java:
    use-haproxy-protocol: false

passthrough-motd: false
passthrough-player-counts: false
legacy-ping-passthrough: false

forward-player-ping: false
max-players: 100
debug-mode: false

show-cooldown: title
show-coordinates: true
disable-bedrock-scaffolding: false

xbox-achievements-enabled: false
log-player-ip-addresses: true
notify-on-new-bedrock-update: false

scoreboard-packet-threshold: 20
enable-proxy-connections: false
mtu: 1400
use-direct-connection: false
disable-compression: false

config-version: 4
`

// splitHostPort splits "host:port"; missing pieces fall back to
// defaults. Port comes out as int since YAML int is what Geyser
// expects (a string would still parse but stir up type confusion in
// ConfigOverrides merges).
func splitHostPort(s, defaultHost string, defaultPort int) (string, int) {
	if s == "" {
		return defaultHost, defaultPort
	}
	host, portStr := splitHostPortStr(s)
	if host == "" {
		host = defaultHost
	}
	if portStr == "" {
		return host, defaultPort
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return host, defaultPort
	}
	return host, port
}

func splitHostPortStr(s string) (host, port string) {
	// IPv6 in brackets: "[::1]:25567"
	if strings.HasPrefix(s, "[") {
		end := strings.Index(s, "]")
		if end < 0 {
			return "", ""
		}
		rest := s[end+1:]
		if !strings.HasPrefix(rest, ":") {
			return s[1:end], ""
		}
		return s[1:end], rest[1:]
	}
	idx := strings.LastIndex(s, ":")
	if idx < 0 {
		return s, ""
	}
	return s[:idx], s[idx+1:]
}

func defaultStr(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}
