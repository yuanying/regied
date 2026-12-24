package apply

import (
	"encoding/base64"
	"slices"
	"strings"
	"testing"
)

const wgConfig = `  resources:
    - kind: WireGuardTunnel
      metadata: {name: wg0}
      spec: {addresses: ["2001:db8::1/64"], listenPort: 51820, privateKeyFile: source}
`

func TestWireGuardRenameReleasesThePortBeforeReload(t *testing.T) {
	host, files, runner := testHost()
	files.put("source", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("x", 32))), 0600)
	engine := New(host, Options{})
	if _, err := engine.Apply(t.Context(), load(t, wgConfig)); err != nil {
		t.Fatal(err)
	}
	runner.ran = nil
	runner.output["ip -j link show type wireguard"] = `[{"ifname":"wg0"}]`
	if _, err := engine.Apply(t.Context(), load(t, strings.Replace(wgConfig, "wg0", "wg1", 1))); err != nil {
		t.Fatal(err)
	}
	cmds := runner.commands()
	del := slices.Index(cmds, "ip link delete dev wg0")
	if del < 0 || del >= slices.Index(cmds, "networkctl reload") {
		t.Fatal(cmds)
	}
}

func TestWireGuardKeyPreviewDoesNotPromiseASessionRestart(t *testing.T) {
	host, files, _ := testHost()
	files.put("source", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("x", 32))), 0600)
	engine := New(host, Options{})
	cfg := load(t, wgConfig)
	if _, err := engine.Apply(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	files.put("source", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("y", 32))), 0600)
	plan, err := engine.Plan(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	var report strings.Builder
	Report(&report, plan)
	if strings.Contains(report.String(), "session will be restarted") || !strings.Contains(report.String(), "WireGuard key") {
		t.Fatal("wrong key rotation preview")
	}
}

func TestWireGuardKeyRotationReloadsWithoutDisclosingEitherKey(t *testing.T) {
	host, files, runner := testHost()
	old := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("a", 32)))
	next := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("b", 32)))
	files.put("source", old, 0600)
	engine := New(host, Options{})
	cfg := load(t, wgConfig)
	if _, err := engine.Apply(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	files.writes = nil
	runner.ran = nil
	files.put("source", next, 0600)
	result, err := engine.Apply(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	var report strings.Builder
	Report(&report, result.Plan)
	if strings.Contains(report.String(), old) || strings.Contains(report.String(), next) {
		t.Fatal("private key disclosed")
	}
	// systemd 257 caches a netdev whose timestamp did not change.
	if !slices.Contains(files.writes, engine.opts.NetworkdDir+"/50-regied-wg0.netdev") {
		t.Fatal("networkd would reuse the cached netdev")
	}
	if !slices.Contains(runner.commands(), "networkctl reload") {
		t.Fatal("networkd still holds the old key")
	}
	for path, file := range files.files {
		if strings.HasSuffix(path, "wg0.key") && file.mode == 0640 && strings.TrimSpace(string(file.data)) == next {
			return
		}
	}
	t.Fatal("no restricted networkd copy of the new key")
}

func TestRemovalRevokesWireGuardEvenIfTheKeyCopyWasAlreadyLost(t *testing.T) {
	host, files, runner := testHost()
	files.put("source", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("x", 32))), 0600)
	engine := New(host, Options{})
	if _, err := engine.Apply(t.Context(), load(t, wgConfig)); err != nil {
		t.Fatal(err)
	}
	files.Remove(engine.opts.NetworkdDir + "/50-regied-wg0.key")
	runner.output["ip -j link show type wireguard"] = `[{"ifname":"wg0"}]`
	if _, err := engine.Apply(t.Context(), load(t, "  resources: []\n")); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(runner.commands(), "ip link delete dev wg0") {
		t.Fatal("the kernel still holds the old key")
	}
}

func TestRemovingWireGuardRetriesRevocationAfterFailedDeletion(t *testing.T) {
	host, files, runner := testHost()
	files.put("source", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("x", 32))), 0600)
	engine := New(host, Options{})
	if _, err := engine.Apply(t.Context(), load(t, wgConfig)); err != nil {
		t.Fatal(err)
	}
	runner.output["ip -j link show type wireguard"] = `[{"ifname":"wg0"},{"ifname":"wg1"}]`
	const del = "ip link delete dev wg0"
	runner.fail[del] = errFake
	cfg := load(t, "  resources: []\n")
	if _, err := engine.Apply(t.Context(), cfg); err == nil {
		t.Fatal("ignored failed revocation")
	}
	delete(runner.fail, del)
	runner.ran = nil
	if _, err := engine.Apply(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(runner.commands(), del) || slices.Contains(runner.commands(), "ip link delete dev wg1") {
		t.Fatal(runner.commands())
	}
	for name := range files.files {
		if strings.HasSuffix(name, "wg0.key") {
			t.Fatal("key was not reclaimed")
		}
	}
}
