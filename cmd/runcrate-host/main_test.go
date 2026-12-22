package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/runcrateai/runcrate-host/internal/config"
	"github.com/runcrateai/runcrate-host/internal/hw"
)

// A host registered before the data-dir marker existed gets it from
// `register` (what the installer runs again), without a token or a call to
// Runcrate, so `run` starts again.
func TestRegisterAlreadyRegisteredClaimsDataDir(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(filepath.Join(data, "vms"), 0o711); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(data, gpuCacheFile), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.HostID, cfg.DataDir, cfg.APIURL = "host-1", data, "http://127.0.0.1:1/unreachable"
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SaveCredential("rch_host_test"); err != nil {
		t.Fatal(err)
	}
	if err := cmdRegister(context.Background(), dir, nil); err != nil {
		t.Fatal(err)
	}
	if !config.OwnsDataDir(data) {
		t.Fatal("register on a registered host left the data directory unclaimed")
	}
}

// The token file must be private to its owner: a group- or world-readable
// one is refused, since another user could have read (or written) it.
func TestReadTokenRefusesSharedFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(p, []byte("rcp_reg_abc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0o640); err != nil { // not subject to the umask
		t.Fatal(err)
	}
	if _, err := readToken(p, nil); err == nil {
		t.Fatal("a group-readable token file was accepted")
	}
	if err := os.Chmod(p, 0o600); err != nil {
		t.Fatal(err)
	}
	if tok, err := readToken(p, nil); err != nil || tok != "rcp_reg_abc" {
		t.Fatalf("0600 token file: %q, %v", tok, err)
	}
	if tok, err := readToken("-", strings.NewReader("  rcp_reg_stdin \nignored\n")); err != nil || tok != "rcp_reg_stdin" {
		t.Fatalf("stdin token: %q, %v", tok, err)
	}
}

func TestHostGPUsBaselineAndTopologyPCIeLinks(t *testing.T) {
	root := t.TempDir()
	write := func(rel, content string) {
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	setupDev := func(addr, curWidth, maxWidth, curSpeed, maxSpeed string) {
		base := "sys/bus/pci/devices/" + addr
		write(base+"/vendor", "0x10de\n")
		write(base+"/device", "0x2204\n")
		write(base+"/class", "0x030000\n")
		write(base+"/current_link_width", curWidth+"\n")
		write(base+"/max_link_width", maxWidth+"\n")
		write(base+"/current_link_speed", curSpeed+"\n")
		write(base+"/max_link_speed", maxSpeed+"\n")
	}
	// Three GPUs: static x8, static x4, and an x1 riser.
	setupDev("0000:01:00.0", "8", "16", "8.0 GT/s PCIe", "16.0 GT/s PCIe")
	setupDev("0000:08:00.0", "4", "16", "8.0 GT/s PCIe", "16.0 GT/s PCIe")
	setupDev("0000:0a:00.0", "1", "16", "2.5 GT/s PCIe", "16.0 GT/s PCIe")

	h := &host{
		cfg: &config.Config{
			GPUIndex: map[string]int{
				"0000:01:00.0": 0,
				"0000:08:00.0": 1,
				"0000:0a:00.0": 2,
			},
		},
		sys: hw.Sys{Root: root},
		gpus: []hw.GPU{
			{Index: 2, Address: "0000:0a:00.0"},
			{Index: 0, Address: "0000:01:00.0"},
			{Index: 1, Address: "0000:08:00.0"},
		},
	}
	h.seedInitialLinkWidths()

	got := h.GPUs()
	if len(got) != 3 || got[0].Health != "ok" || got[1].Health != "ok" || got[2].Health != "degraded" {
		t.Fatalf("initial GPUs health = %+v, want [ok, ok, degraded]", got)
	}

	// Runtime link drop on GPU 0 (x8 -> x4) must be flagged degraded even though 4 >= MinLinkWidth.
	write("sys/bus/pci/devices/0000:01:00.0/current_link_width", "4\n")
	got = h.GPUs()
	if got[0].Health != "degraded" || got[1].Health != "ok" || got[2].Health != "degraded" {
		t.Fatalf("after runtime drop x8->x4: %+v, want [degraded, ok, degraded]", got)
	}

	// Recovering back to startup x8 restores ok.
	write("sys/bus/pci/devices/0000:01:00.0/current_link_width", "8\n")
	got = h.GPUs()
	if got[0].Health != "ok" {
		t.Fatalf("after recovery to x8: %+v, want ok", got[0])
	}

	// Topology reports per-GPU PCIe links sorted by GPU index.
	topo := h.Topology()
	if len(topo.PCIeLinks) != 3 {
		t.Fatalf("topo.PCIeLinks = %+v", topo.PCIeLinks)
	}
	if topo.PCIeLinks[0].Index != 0 || topo.PCIeLinks[0].Width != 8 || topo.PCIeLinks[0].Gen != 3 || topo.PCIeLinks[0].MaxGen != 4 {
		t.Fatalf("GPU 0 link = %+v", topo.PCIeLinks[0])
	}
	if topo.PCIeLinks[1].Index != 1 || topo.PCIeLinks[1].Width != 4 {
		t.Fatalf("GPU 1 link = %+v", topo.PCIeLinks[1])
	}
	if topo.PCIeLinks[2].Index != 2 || topo.PCIeLinks[2].Width != 1 {
		t.Fatalf("GPU 2 link = %+v", topo.PCIeLinks[2])
	}

	// Status formatter displays Gen+Width cleanly.
	if s := formatPCIeLink(hw.PCIeLink{Width: 8, Gen: 1, MaxGen: 3}); s != "Gen3x8" {
		t.Fatalf("formatPCIeLink = %q, want Gen3x8", s)
	}
	if s := formatPCIeLink(hw.PCIeLink{Width: 4}); s != "x4" {
		t.Fatalf("formatPCIeLink no-gen = %q, want x4", s)
	}
	if s := formatPCIeLink(hw.PCIeLink{}); s != "" {
		t.Fatalf("formatPCIeLink empty = %q, want empty", s)
	}
}
