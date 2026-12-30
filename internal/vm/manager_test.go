package vm

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/runcrateai/runcrate-host/internal/hw"
	"github.com/runcrateai/runcrate-host/internal/metadata"
	"github.com/runcrateai/runcrate-host/internal/vfio"
)

// fakeHost fakes systemd, qemu-img, genisoimage and ip.
type fakeHost struct {
	mu      sync.Mutex
	units   map[string]string
	calls   []string
	started []string // vm ids in start order
	onStart func(id string)
	failRun bool
}

func (f *fakeHost) RunInput(ctx context.Context, _ []byte, name string, args ...string) ([]byte, error) {
	return f.Run(ctx, name, args...)
}

func (f *fakeHost) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	f.calls = append(f.calls, name+" "+strings.Join(args, " "))
	f.mu.Unlock()
	switch name {
	case "systemd-run":
		if f.failRun {
			return nil, fmt.Errorf("systemd-run failed")
		}
		u := strings.TrimPrefix(args[0], "--unit=")
		id := strings.TrimSuffix(strings.TrimPrefix(u, "runcrate-vm-"), ".service")
		f.mu.Lock()
		f.units[u] = "active"
		f.started = append(f.started, id)
		cb := f.onStart
		f.mu.Unlock()
		if cb != nil {
			go cb(id)
		}
	case "systemctl":
		f.mu.Lock()
		defer f.mu.Unlock()
		switch args[0] {
		case "show":
			if s, ok := f.units[args[len(args)-1]]; ok {
				return []byte(s + "\n"), nil
			}
			return []byte("inactive\n"), nil
		case "stop":
			f.units[args[1]] = "inactive"
		}
	case "qemu-img":
		for i, a := range args {
			if a == "-b" {
				return nil, os.WriteFile(args[i+2], []byte("qcow2 overlay"), 0o600)
			}
		}
	case "genisoimage":
		for i, a := range args {
			if a == "-output" {
				return nil, os.WriteFile(args[i+1], []byte("iso"), 0o600)
			}
		}
	}
	return nil, nil
}

func (f *fakeHost) startedIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.started...)
}

type fakeImages struct{ path string }

func (f fakeImages) Local(ctx context.Context, v string) (string, string, error) {
	return f.Ensure(ctx, v)
}

func (f fakeImages) Ensure(ctx context.Context, v string) (string, string, error) {
	if v == "" {
		v = "v1"
	}
	return f.path, v, nil
}

type fixture struct {
	m    *Manager
	host *fakeHost
	root string
}

// newFixture builds a manager over a fake sysfs with two GPUs already on
// vfio-pci (each with an audio companion).
func newFixture(t *testing.T) *fixture {
	t.Helper()
	root := t.TempDir()
	for i, a := range []string{"0000:41:00.0", "0000:42:00.0"} {
		for _, fn := range []string{a, a[:len(a)-1] + "1"} {
			d := filepath.Join(root, "sys/bus/pci/devices", fn)
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
			_ = os.Symlink(filepath.Join(root, "sys/bus/pci/drivers/vfio-pci"), filepath.Join(d, "driver"))
			_ = os.Symlink(filepath.Join(root, "sys/kernel/iommu_groups", fmt.Sprint(20+i)), filepath.Join(d, "iommu_group"))
			_ = os.WriteFile(filepath.Join(d, "resource"), []byte(fmt.Sprintf("0x%x 0x%x 0x14220c\n", 0x200000000000+i*0x10000000000, 0x200000000000+i*0x10000000000+0x1fffffffff)), 0o644)
		}
	}
	gpus := []hw.GPU{
		{Index: 0, Address: "0000:41:00.0", Companions: []string{"0000:41:00.1"}},
		{Index: 1, Address: "0000:42:00.0", Companions: []string{"0000:42:00.1"}},
	}
	_, subnet, _ := net.ParseCIDR("10.254.0.0/16")
	host := &fakeHost{units: map[string]string{}}
	img := filepath.Join(root, "data/images/v1.qcow2")
	_ = os.MkdirAll(filepath.Dir(img), 0o711)
	_ = os.WriteFile(img, []byte("base"), 0o444)
	vars := filepath.Join(root, "OVMF_VARS.fd")
	_ = os.WriteFile(vars, []byte("vars"), 0o644)
	m := &Manager{
		DataDir: filepath.Join(root, "data"), Net: &Network{Subnet: subnet, Run: host, ProcRoot: root},
		Meta: metadata.New(subnet), Run: host, Sys: hw.Sys{Root: root}, VFIO: vfio.Sysfs{Root: root},
		Images: fakeImages{img}, Firmware: Firmware{Code: "/fw/CODE.fd", Vars: vars},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), GPUs: gpus,
		HostThreads: 64, HostRAMGB: 512, BootWait: time.Millisecond,
	}
	// ProcRoot: let sysctl writes land.
	_ = os.MkdirAll(filepath.Join(root, "proc/sys/net/ipv4"), 0o755)
	return &fixture{m: m, host: host, root: root}
}

func (f *fixture) prepTap(t *testing.T, id string) {
	tap := tapName(id)
	for _, d := range []string{"proc/sys/net/ipv4/conf/" + tap, "proc/sys/net/ipv6/conf/" + tap} {
		if err := os.MkdirAll(filepath.Join(f.root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// answerEphemeral makes throwaway VMs post body as their result.
func (f *fixture) answerEphemeral(body string) {
	f.host.onStart = func(id string) {
		if !strings.HasPrefix(id, "scrub-") && !strings.HasPrefix(id, "bench-") {
			return
		}
		for i := 0; i < 200; i++ {
			f.m.mu.Lock()
			r, ok := f.m.vms[id]
			ip := ""
			if ok {
				ip = r.GuestIP
			}
			f.m.mu.Unlock()
			if ip != "" {
				req := httptest.NewRequest("POST", "/runcrate/v1/ephemeral-result", strings.NewReader(body))
				req.RemoteAddr = ip + ":1234"
				f.m.Meta.Handler().ServeHTTP(httptest.NewRecorder(), req)
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
}

func spec(id string, gpus ...int) Spec {
	return Spec{ID: id, GPUIndexes: gpus, VCPUs: 8, RAMGB: 64, DiskGB: 100, CloudInit: "#!/bin/bash\necho launch\n"}
}

func TestCreatePassesTheGPUAndIsIdempotent(t *testing.T) {
	f := newFixture(t)
	f.prepTap(t, "vm-a")
	ctx := context.Background()
	st, err := f.m.Create(ctx, spec("vm-a", 1))
	if err != nil || st != StateRunning {
		t.Fatalf("Create = %q, %v", st, err)
	}
	var run string
	for _, c := range f.host.calls {
		if strings.HasPrefix(c, "systemd-run") {
			run = c
		}
	}
	for _, want := range []string{"vfio-pci,host=0000:42:00.0", "ifname=" + tapName("vm-a"), "-m 64G", "-smp 8,", "LimitMEMLOCK=infinity", "X-PciMmio64Mb"} {
		if !strings.Contains(run, want) {
			t.Fatalf("qemu command lacks %q:\n%s", want, run)
		}
	}
	if strings.Contains(run, "0000:41:00.0") {
		t.Fatal("a GPU the VM didn't ask for was passed through")
	}
	if _, err := f.m.Create(ctx, spec("vm-a", 1)); err != nil {
		t.Fatal(err)
	}
	if n := len(f.host.startedIDs()); n != 1 {
		t.Fatalf("second create started qemu again (%d starts)", n)
	}
	if _, err := f.m.Create(ctx, spec("vm-b", 1)); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Fatalf("double-booked GPU: %v", err)
	}
	list := f.m.List(ctx)
	if len(list) != 1 || list[0].VMID != "vm-a" || list[0].State != StateRunning {
		t.Fatalf("List = %+v", list)
	}
	if b, err := os.ReadFile(filepath.Join(f.m.DataDir, "vms/vm-a/seed/user-data")); err == nil {
		t.Fatalf("the plain seed (with the launch script) must not be left on disk: %s", b)
	}
}

func TestGuestPowerOffShowsStopped(t *testing.T) {
	f := newFixture(t)
	f.prepTap(t, "vm-a")
	ctx := context.Background()
	if _, err := f.m.Create(ctx, spec("vm-a", 0)); err != nil {
		t.Fatal(err)
	}
	f.host.mu.Lock()
	delete(f.host.units, unit("vm-a"))
	f.host.mu.Unlock()
	if l := f.m.List(ctx); l[0].State != StateStopped {
		t.Fatalf("state = %s", l[0].State)
	}
}

func TestDestroyWipesAndScrubsBeforeReuse(t *testing.T) {
	f := newFixture(t)
	f.m.Scrub = true
	f.answerEphemeral(`{"ok":true,"mode":"scrub","gpus":[{"uuid":"GPU-a","ok":true,"vram_gb":80,"mem_tested_gb":79.2}]}`)
	for _, id := range []string{"vm-a", "vm-b", "scrub-vm-a"} {
		f.prepTap(t, id)
	}
	ctx := context.Background()
	if _, err := f.m.Create(ctx, spec("vm-a", 0)); err != nil {
		t.Fatal(err)
	}
	disk := filepath.Join(f.m.DataDir, "vms/vm-a/disk.qcow2")
	if _, err := os.Stat(disk); err != nil {
		t.Fatal(err)
	}
	if err := f.m.Destroy(ctx, "vm-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(f.m.DataDir, "vms/vm-a")); !os.IsNotExist(err) {
		t.Fatal("vm dir still there after destroy")
	}
	if _, err := os.Stat(filepath.Join(f.m.DataDir, "vms/.wipe-vm-a")); !os.IsNotExist(err) {
		t.Fatal("wipe dir still there after destroy")
	}
	// The GPU is not free until the scrub is done; a new VM waits for it.
	if _, err := f.m.Create(ctx, spec("vm-b", 0)); err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	started := f.host.startedIDs()
	if len(started) != 3 || started[0] != "vm-a" || !strings.HasPrefix(started[1], "scrub-") || started[2] != "vm-b" {
		t.Fatalf("start order = %v, want vm-a, a scrub, then vm-b", started)
	}
	if _, err := os.Stat(f.m.scrubMarker("vm-a")); !os.IsNotExist(err) {
		t.Fatal("scrub marker left behind")
	}
}

func TestFailedScrubHoldsTheGPU(t *testing.T) {
	f := newFixture(t)
	f.m.Scrub = true
	f.answerEphemeral(`{"ok":false,"error":"12 words read back wrong","gpus":[{"uuid":"GPU-a","ok":false}]}`)
	for _, id := range []string{"vm-a", "vm-b", "scrub-vm-a"} {
		f.prepTap(t, id)
	}
	ctx := context.Background()
	if _, err := f.m.Create(ctx, spec("vm-a", 0)); err != nil {
		t.Fatal(err)
	}
	if err := f.m.Destroy(ctx, "vm-a"); err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	if _, err := f.m.Create(ctx, spec("vm-b", 0)); err == nil || !strings.Contains(err.Error(), "held back") {
		t.Fatalf("held GPU was rented: %v", err)
	}
	if free := f.m.FreeGPUs(false); len(free) != 1 || free[0] != 1 {
		t.Fatalf("FreeGPUs(false) = %v", free)
	}
	if free := f.m.FreeGPUs(true); len(free) != 2 {
		t.Fatalf("FreeGPUs(true) = %v", free)
	}
	f.m.ClearHold([]int{0})
	if _, err := f.m.Create(ctx, spec("vm-b", 0)); err != nil {
		t.Fatal(err)
	}
}

// recImages records which of Ensure and Local each VM asked, and for what.
type recImages struct {
	path  string
	mu    sync.Mutex
	calls []string
}

func (r *recImages) Ensure(ctx context.Context, v string) (string, string, error) {
	r.mu.Lock()
	r.calls = append(r.calls, "ensure "+v)
	r.mu.Unlock()
	return fakeImages{r.path}.Ensure(ctx, v)
}

func (r *recImages) Local(ctx context.Context, v string) (string, string, error) {
	r.mu.Lock()
	r.calls = append(r.calls, "local "+v)
	r.mu.Unlock()
	return fakeImages{r.path}.Local(ctx, v)
}

func TestThrowawayVMBootsTheGivenImage(t *testing.T) {
	f := newFixture(t)
	imgs := &recImages{path: filepath.Join(f.root, "data/images/v1.qcow2")}
	f.m.Images = imgs
	f.answerEphemeral(`{"ok":true,"gpus":[]}`)
	for _, id := range []string{"bench-1", "bench-2"} {
		f.prepTap(t, id)
	}
	ctx := context.Background()
	// With a version (the benchmark's), Ensure: it downloads a missing one.
	if _, v, err := f.m.RunEphemeral(ctx, "bench-1", "", "20261101-1", []int{0}, "#!/bin/bash\n", time.Minute, nil); err != nil || v != "20261101-1" {
		t.Fatalf("RunEphemeral(20261101-1) = %q, %v", v, err)
	}
	// Without one, Local: whatever image is already here.
	if _, v, err := f.m.RunEphemeral(ctx, "bench-2", "", "", []int{0}, "#!/bin/bash\n", time.Minute, nil); err != nil || v != "v1" {
		t.Fatalf("RunEphemeral(\"\") = %q, %v", v, err)
	}
	imgs.mu.Lock()
	defer imgs.mu.Unlock()
	if len(imgs.calls) != 2 || imgs.calls[0] != "ensure 20261101-1" || imgs.calls[1] != "local " {
		t.Fatalf("image calls = %q", imgs.calls)
	}
}

func TestNVSwitchNodeIsRentedWhole(t *testing.T) {
	f := newFixture(t)
	f.m.NVSwitches = []string{"0000:a0:00.0"}
	d := filepath.Join(f.root, "sys/bus/pci/devices/0000:a0:00.0")
	_ = os.MkdirAll(d, 0o755)
	_ = os.Symlink(filepath.Join(f.root, "sys/bus/pci/drivers/vfio-pci"), filepath.Join(d, "driver"))
	_ = os.Symlink(filepath.Join(f.root, "sys/kernel/iommu_groups/90"), filepath.Join(d, "iommu_group"))
	f.prepTap(t, "vm-a")
	ctx := context.Background()
	if _, err := f.m.Create(ctx, spec("vm-a", 0)); err == nil {
		t.Fatal("partial VM on an NVSwitch node was accepted")
	}
	if _, err := f.m.Create(ctx, spec("vm-a", 0, 1)); err != nil {
		t.Fatal(err)
	}
	f.m.mu.Lock()
	pt := strings.Join(f.m.vms["vm-a"].PassThrough, ",")
	f.m.mu.Unlock()
	if pt != "0000:41:00.0,0000:42:00.0,0000:a0:00.0" {
		t.Fatalf("pass-through = %s", pt)
	}
}

func TestCapacityAndBadInput(t *testing.T) {
	f := newFixture(t)
	f.m.HostThreads = 16
	ctx := context.Background()
	s := spec("vm-a", 0)
	s.VCPUs = 15
	if _, err := f.m.Create(ctx, s); err == nil || !strings.Contains(err.Error(), "vcpus") {
		t.Fatalf("over-committed vcpus: %v", err)
	}
	if _, err := f.m.Create(ctx, spec("vm-a", 7)); err == nil {
		t.Fatal("unknown GPU index accepted")
	}
	if _, err := f.m.Create(ctx, spec("a/../../b", 0)); err == nil {
		t.Fatal("path-like vm id accepted")
	}
	if len(f.host.startedIDs()) != 0 {
		t.Fatal("refused specs started qemu")
	}
}

func TestQemuFailureCleansUp(t *testing.T) {
	f := newFixture(t)
	f.host.failRun = true
	f.prepTap(t, "vm-a")
	ctx := context.Background()
	if _, err := f.m.Create(ctx, spec("vm-a", 0)); err == nil {
		t.Fatal("want error")
	}
	if _, err := os.Stat(filepath.Join(f.m.DataDir, "vms/vm-a")); !os.IsNotExist(err) {
		t.Fatal("failed vm left its disk behind")
	}
	if free := f.m.FreeGPUs(false); len(free) != 2 {
		t.Fatalf("GPU not released after a failed create: %v", free)
	}
}

func TestLoadResumesRunningAndDropsHalfMade(t *testing.T) {
	f := newFixture(t)
	f.prepTap(t, "vm-run")
	f.prepTap(t, "vm-half")
	ctx := context.Background()
	if _, err := f.m.Create(ctx, spec("vm-run", 0)); err != nil {
		t.Fatal(err)
	}
	// A create that died part-way.
	half := &Record{Spec: spec("vm-half", 1), Slot: 9, Tap: tapName("vm-half"), State: StateCreating, Want: true}
	_ = os.MkdirAll(f.m.dir("vm-half"), 0o700)
	if err := f.m.save(half); err != nil {
		t.Fatal(err)
	}
	// The VM's own directory belongs to its QEMU: a record planted there
	// (asking to tear down the host's bridge) must not be what Load trusts.
	forged := `{"id":"vm-run","tap":"br0","want":false,"state":"running"}`
	if err := os.WriteFile(filepath.Join(f.m.dir("vm-run"), "vm.json"), []byte(forged), 0o600); err != nil {
		t.Fatal(err)
	}
	// Host reboot: no units, fresh manager.
	host := &fakeHost{units: map[string]string{}}
	m2 := &Manager{
		DataDir: f.m.DataDir, Net: &Network{Subnet: f.m.Net.Subnet, Run: host, ProcRoot: f.root},
		Meta: metadata.New(f.m.Net.Subnet), Run: host, Sys: f.m.Sys, VFIO: f.m.VFIO, Images: f.m.Images,
		Firmware: f.m.Firmware, Log: f.m.Log, GPUs: f.m.GPUs, HostThreads: 64, HostRAMGB: 512, BootWait: time.Millisecond,
	}
	// Uninstall reads the records without resuming anything; it must see both.
	m3 := &Manager{DataDir: f.m.DataDir, Net: m2.Net, Meta: m2.Meta, Run: host, Sys: f.m.Sys, VFIO: f.m.VFIO, Log: f.m.Log}
	if err := m3.Load(ctx, false); err != nil {
		t.Fatal(err)
	}
	if ids := m3.IDs(); len(ids) != 2 || ids[0] != "vm-half" || ids[1] != "vm-run" {
		t.Fatalf("Load without resume found %v, want [vm-half vm-run]", ids)
	}
	if err := m2.Load(ctx, true); err != nil {
		t.Fatal(err)
	}
	if got := host.startedIDs(); len(got) != 1 || got[0] != "vm-run" {
		t.Fatalf("restarted %v, want [vm-run]", got)
	}
	l := m2.List(ctx)
	if len(l) != 1 || l[0].VMID != "vm-run" || l[0].State != StateRunning {
		t.Fatalf("List after reboot = %+v", l)
	}
}

func TestUserDataKeepsTheLaunchScriptVerbatim(t *testing.T) {
	script := "#!/bin/bash\nset -e\necho 'runcrate launch'\n"
	ud, err := UserData(script)
	if err != nil || string(ud) != script {
		t.Fatalf("UserData = %q, %v", ud, err)
	}
	if _, err := UserData("echo no shebang"); err == nil {
		t.Fatal("a launch script without #! was accepted")
	}
}

func TestRulesetIsolatesVMs(t *testing.T) {
	_, subnet, _ := net.ParseCIDR("10.254.0.0/16")
	n := &Network{Subnet: subnet}
	rs := n.Ruleset([]string{"203.0.113.0/26", "198.51.100.1/32"})
	for _, want := range []string{
		`iifname "rc-*" oifname "rc-*" drop`, // VM to VM
		`iifname "rc-*" ip daddr @bogons4 drop`,
		`iifname "rc-*" ip daddr @partner4 drop`,
		`elements = { 203.0.113.0/26, 198.51.100.1/32 }`,
		`fib saddr . iif oif missing drop`,
		`ip saddr != 10.254.0.0/16 drop`,
		`iifname != "lo" icmp type destination-unreachable @th,160,32 0x7f000006 drop`,
		`iifname != "lo" icmp type destination-unreachable @th,192,32 0x7f000006 drop`,
		`iifname "rc-*" ct state established,related ct direction reply accept`,
		`iifname "rc-*" drop`, // VM to host
		`oifname "rc-*" ct state established,related ct direction reply accept`,
		`oifname "rc-*" drop`, // nothing new into a VM
		`redirect to :980`,    // metadata
		`"192.168.0.0/16"`, `10.0.0.0/8`, `172.16.0.0/12`, `169.254.0.0/16`, `100.64.0.0/10`,
		`ip saddr 10.254.0.0/16 oifname != "rc-*" masquerade`,
	} {
		if !strings.Contains(rs, strings.Trim(want, `"`)) {
			t.Fatalf("ruleset lacks %q:\n%s", want, rs)
		}
	}
	if strings.Contains(rs, "\t\tdrop\n\t}\n\tchain postrouting") {
		t.Fatal("forward guard present although forwarding was on")
	}
	n.ForwardWasOff = true
	if !strings.Contains(n.Ruleset(nil), "\t\tdrop\n\t}\n\tchain postrouting") {
		t.Fatal("forward guard missing although forwarding was off before install")
	}
	h, g, _ := n.Slot(3)
	if h.String() != "10.254.0.13" || g.String() != "10.254.0.14" {
		t.Fatalf("slot 3 = %s %s", h, g)
	}
	if _, _, err := n.Slot(n.MaxSlots()); err == nil {
		t.Fatal("slot past the subnet accepted")
	}
}

func TestMMIOWindowFitsBARs(t *testing.T) {
	f := newFixture(t)
	// Each fake GPU has a 128 GiB BAR (and its companion another).
	mb := MMIO64For(f.root, []string{"0000:41:00.0", "0000:42:00.0"})
	if mb < 2*2*128<<10 || mb&(mb-1) != 0 {
		t.Fatalf("mmio = %d MB", mb)
	}
	if MMIO64For(f.root, nil) != 32<<10 {
		t.Fatal("minimum window is 32 GiB")
	}
}

// The host keeps max(8 GB, 12% rounded up), as the control plane counts it.
func TestReserveRAMGB(t *testing.T) {
	for total, want := range map[int]int{16: 8, 64: 8, 66: 8, 67: 9, 188: 23, 504: 61, 512: 62, 2048: 246} {
		if got := ReserveRAMGB(total); got != want {
			t.Errorf("ReserveRAMGB(%d) = %d, want %d", total, got, want)
		}
	}
}

func TestQemuSpecRootPortsDisableIOReserve(t *testing.T) {
	// 8x HGX Hopper has 8 GPUs + 4 NVSwitches = 12 pcie-root-ports. Every root
	// port must set io-reserve=0 so OVMF does not exhaust 16-bit PCI I/O space.
	var devs []string
	for i := 0; i < 12; i++ {
		devs = append(devs, fmt.Sprintf("0000:%02x:00.0", 0x10+i))
	}
	args := strings.Join(QemuSpec{
		Name: "hgx8", Dir: "/tmp/vm", VCPUs: 64, RAMGB: 512,
		Disk: "/tmp/vm/disk.qcow2", Base: "/tmp/base.qcow2", Seed: "/tmp/vm/seed.iso",
		Tap: "rc-hgx8", MAC: "52:54:00:00:00:01",
		Firmware:    Firmware{Code: "/usr/share/OVMF/OVMF_CODE.fd", Vars: "/usr/share/OVMF/OVMF_VARS.fd"},
		PassThrough: devs,
		MMIO64MB:    4096 << 10,
	}.Args(), " ")
	for i, d := range devs {
		wantRP := fmt.Sprintf("pcie-root-port,id=rp%d,chassis=%d,io-reserve=0", i, i+1)
		if !strings.Contains(args, wantRP) {
			t.Fatalf("missing %q in qemu args: %s", wantRP, args)
		}
		wantVFIO := fmt.Sprintf("vfio-pci,host=%s,bus=rp%d", d, i)
		if !strings.Contains(args, wantVFIO) {
			t.Fatalf("missing %q in qemu args: %s", wantVFIO, args)
		}
	}
}

func TestRunEphemeralScalesRAMForMultiGPU(t *testing.T) {
	f := newFixture(t)
	f.m.HostRAMGB = 512
	f.m.HostThreads = 64
	f.m.GPUs = nil
	var idxs []int
	for i := 0; i < 8; i++ {
		addr := fmt.Sprintf("0000:%02x:00.0", 0x41+i)
		d := filepath.Join(f.root, "sys/bus/pci/devices", addr)
		_ = os.MkdirAll(d, 0o755)
		_ = os.Symlink(filepath.Join(f.root, "sys/bus/pci/drivers/vfio-pci"), filepath.Join(d, "driver"))
		_ = os.Symlink(filepath.Join(f.root, "sys/kernel/iommu_groups", fmt.Sprintf("%d", 20+i)), filepath.Join(d, "iommu_group"))
		f.m.GPUs = append(f.m.GPUs, hw.GPU{Index: i, Address: addr, IOMMUGroup: fmt.Sprintf("%d", 20+i)})
		idxs = append(idxs, i)
	}
	f.answerEphemeral(`{"ok":true,"gpus":[]}`)
	f.prepTap(t, "bench-8gpu")
	if _, _, err := f.m.RunEphemeral(context.Background(), "bench-8gpu", "", "", idxs, "#!/bin/bash\n", time.Minute, nil); err != nil {
		t.Fatalf("RunEphemeral(8gpu) = %v", err)
	}
	f.host.mu.Lock()
	calls := append([]string(nil), f.host.calls...)
	f.host.mu.Unlock()
	found32G := false
	for _, c := range calls {
		if strings.Contains(c, "qemu-system-x86_64") && strings.Contains(c, "-m 32G") {
			found32G = true
			break
		}
	}
	if !found32G {
		t.Fatalf("expected 8-GPU throwaway VM to use -m 32G; calls=%v", calls)
	}
	// Smaller host clamps the scaled RAM to HostRAMGB - ReserveRAMGB.
	f.m.HostRAMGB = 24 // ReserveRAMGB(24) = 8 -> 16 GB max
	f.prepTap(t, "bench-8gpu-small")
	if _, _, err := f.m.RunEphemeral(context.Background(), "bench-8gpu-small", "", "", idxs, "#!/bin/bash\n", time.Minute, nil); err != nil {
		t.Fatalf("RunEphemeral(8gpu small host) = %v", err)
	}
	f.host.mu.Lock()
	calls = append([]string(nil), f.host.calls...)
	f.host.mu.Unlock()
	found16G := false
	for _, c := range calls {
		if strings.Contains(c, "bench-8gpu-small") && strings.Contains(c, "-m 16G") {
			found16G = true
			break
		}
	}
	if !found16G {
		t.Fatalf("expected small-host 8-GPU throwaway VM to clamp to -m 16G; calls=%v", calls)
	}
	// Single-GPU throwaway VM keeps the 16 GB floor.
	f.m.HostRAMGB = 512
	f.prepTap(t, "bench-1gpu")
	if _, _, err := f.m.RunEphemeral(context.Background(), "bench-1gpu", "", "", []int{0}, "#!/bin/bash\n", time.Minute, nil); err != nil {
		t.Fatalf("RunEphemeral(1gpu) = %v", err)
	}
	// Partial-host: an existing customer VM holds most RAM; throwaway VM shrinks to remaining free RAM.
	f.m.HostRAMGB = 64 // ReserveRAMGB(64) = 8 -> 56 GB total for VMs
	f.prepTap(t, "cust-1")
	if _, err := f.m.Create(context.Background(), Spec{ID: "cust-1", GPUIndexes: []int{0}, VCPUs: 4, RAMGB: 44}); err != nil {
		t.Fatalf("Create(cust-1) = %v", err)
	}
	f.prepTap(t, "bench-partial")
	if _, _, err := f.m.RunEphemeral(context.Background(), "bench-partial", "", "", idxs[1:], "#!/bin/bash\n", time.Minute, nil); err != nil {
		t.Fatalf("RunEphemeral(partial host) = %v", err)
	}
	f.host.mu.Lock()
	calls = append([]string(nil), f.host.calls...)
	f.host.mu.Unlock()
	found1GPU16G, foundPartial12G := false, false
	for _, c := range calls {
		if strings.Contains(c, "bench-1gpu") && strings.Contains(c, "-m 16G") {
			found1GPU16G = true
		}
		if strings.Contains(c, "bench-partial") && strings.Contains(c, "-m 12G") {
			foundPartial12G = true
		}
	}
	if !found1GPU16G {
		t.Fatalf("expected 1-GPU throwaway VM to use -m 16G; calls=%v", calls)
	}
	if !foundPartial12G {
		t.Fatalf("expected partial-host throwaway VM to clamp to remaining 12G; calls=%v", calls)
	}
}

func TestPartialVRAMScrubHoldsTheGPU(t *testing.T) {
	f := newFixture(t)
	f.m.Scrub = true
	f.m.GPUs[0].UUID = "GPU-a"
	f.m.GPUs[0].VRAMGB = 80
	// Only 0.02 GB out of 80 GB scrubbed: must fail checkScrub and hold the GPU.
	f.answerEphemeral(`{"ok":true,"mode":"scrub","gpus":[{"uuid":"GPU-a","ok":true,"vram_gb":80,"mem_tested_gb":0.02}]}`)
	f.prepTap(t, "vm-a")
	f.prepTap(t, "vm-b")
	ctx := context.Background()
	if _, err := f.m.Create(ctx, spec("vm-a", 0)); err != nil {
		t.Fatal(err)
	}
	if err := f.m.Destroy(ctx, "vm-a"); err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	if !f.m.HeldGPUs()[0] {
		t.Fatal("partial-VRAM scrub did not hold GPU 0")
	}
	if _, err := f.m.Create(ctx, spec("vm-b", 0)); err == nil || !strings.Contains(err.Error(), "held back") {
		t.Fatalf("partially scrubbed GPU was rented: %v", err)
	}
	// Host-known VRAM branch: 59/60 GB passes 90% of reported vram_gb, but fails 85% of host's 80 GB spec.
	if err := f.m.checkScrub([]byte(`{"ok":true,"gpus":[{"uuid":"GPU-a","ok":true,"vram_gb":60,"mem_tested_gb":59}]}`), []int{0}); err == nil || !strings.Contains(err.Error(), "vs expected 80 GB") {
		t.Fatalf("expected host-known VRAM mismatch error, got: %v", err)
	}
}

type fakeVersionRunner struct {
	version string
}

func (f fakeVersionRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	if name == "systemctl" && len(args) == 1 && args[0] == "--version" {
		return []byte(f.version), nil
	}
	return nil, nil
}
func (f fakeVersionRunner) RunInput(ctx context.Context, _ []byte, name string, args ...string) ([]byte, error) {
	return f.Run(ctx, name, args...)
}

func TestConfinementIsolatesIPCShmAndIP(t *testing.T) {
	// Ubuntu 24.04 (systemd 255): includes PrivateIPC=yes.
	m255 := &Manager{QemuUser: "runcrate-vm", Run: fakeVersionRunner{version: "systemd 255 (255.4-1ubuntu8.4)\n"}}
	args255 := strings.Join(m255.confinement("runcrate-vm-0", "/var/lib/runcrate-host/vms/vm-1", []string{"/dev/vfio/20"}), " ")
	for _, want := range []string{
		"--property=PrivateIPC=yes",
		"--property=InaccessiblePaths=/dev/shm",
		"--property=IPAddressDeny=any",
	} {
		if !strings.Contains(args255, want) {
			t.Fatalf("systemd 255 confinement missing %q:\n%s", want, args255)
		}
	}
	// Ubuntu 22.04 (systemd 249): must omit PrivateIPC=yes (added in systemd 250) while keeping /dev/shm and IPAddressDeny.
	m249 := &Manager{QemuUser: "runcrate-vm", Run: fakeVersionRunner{version: "systemd 249 (249.11-0ubuntu3.12)\n"}}
	args249 := strings.Join(m249.confinement("runcrate-vm-0", "/var/lib/runcrate-host/vms/vm-1", []string{"/dev/vfio/20"}), " ")
	if strings.Contains(args249, "PrivateIPC") {
		t.Fatalf("systemd 249 confinement must not include PrivateIPC:\n%s", args249)
	}
	for _, want := range []string{"--property=InaccessiblePaths=/dev/shm", "--property=IPAddressDeny=any"} {
		if !strings.Contains(args249, want) {
			t.Fatalf("systemd 249 confinement missing %q:\n%s", want, args249)
		}
	}
}

func TestStopAndWipeAllRemovesDisksAndSeeds(t *testing.T) {
	f := newFixture(t)
	f.m.Scrub = true
	f.prepTap(t, "vm-a")
	ctx := context.Background()
	if _, err := f.m.Create(ctx, spec("vm-a", 0)); err != nil {
		t.Fatal(err)
	}
	f.m.StopAndWipeAll(ctx)
	if _, err := os.Stat(filepath.Join(f.m.DataDir, "vms/vm-a")); !os.IsNotExist(err) {
		t.Fatal("vm dir still exists after StopAndWipeAll")
	}
	if _, err := os.Stat(f.m.recPath("vm-a")); !os.IsNotExist(err) {
		t.Fatal("vm record still exists after StopAndWipeAll")
	}
	if _, err := os.Stat(f.m.scrubMarker("vm-a")); !os.IsNotExist(err) {
		t.Fatal("StopAndWipeAll must not start background scrubs on a revoked host")
	}
	if !f.m.HeldGPUs()[0] {
		t.Fatal("StopAndWipeAll must hold unscrubbed GPUs of started customer VMs")
	}
	if len(f.m.IDs()) != 0 {
		t.Fatalf("IDs left after StopAndWipeAll: %v", f.m.IDs())
	}
}

func TestWipeDirFailsClosedWithoutUnlinkingOnError(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(f.m.DataDir, "vms/.wipe-ro")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(dir, "seed.iso")
	if err := os.WriteFile(secret, []byte("customer-token"), 0o400); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(secret, 0o600) }()
	if os.Geteuid() == 0 {
		t.Skip("root bypasses 0400 write refusal")
	}
	if err := f.m.wipeDir(dir); err == nil {
		t.Fatal("wipeDir succeeded on unwritable file")
	}
	if _, err := os.Stat(secret); err != nil {
		t.Fatalf("unwiped file was unlinked despite zeroFile error: %v", err)
	}
	// Once writable again, retry wipes and removes cleanly.
	if err := os.Chmod(secret, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.m.wipeDir(dir); err != nil {
		t.Fatalf("retry wipeDir failed: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("wiped dir still exists after retry")
	}
}

func TestScriptsResetMIGAndCheckModes(t *testing.T) {
	bench := BenchScript(IsolationTargets{})
	for name, script := range map[string]string{"scrub": ScrubScript, "bench": bench} {
		for _, want := range []string{
			`nvidia-smi mig -i "$i" -dci`,
			`nvidia-smi mig -i "$i" -dgi`,
			`nvidia-smi -i "$i" -mig 0`,
			`nvidia-smi -i "$i" -c DEFAULT`,
			`GPU modes could not be reset:`,
		} {
			if !strings.Contains(script, want) {
				t.Fatalf("%s script missing %q", name, want)
			}
		}
		if strings.Index(script, `mig -i "$i" -dgi`) > strings.Index(script, `-mig 0`) {
			t.Fatalf("%s script must destroy MIG instances before -mig 0", name)
		}
	}
	// Execute gpuModeReset under real bash with stubbed nvidia-smi/systemctl/lspci.
	// Fixture files preserve real newlines so multi-GPU outputs test end-to-end, and
	// single-character CWD files (N, A, S, t) catch any accidental [N/A]/[Not Supported] globbing.
	runReset := func(t *testing.T, beforeModes, afterModes string, onChange ...string) (string, []string) {
		t.Helper()
		dir := t.TempDir()
		bin := filepath.Join(dir, "bin")
		_ = os.MkdirAll(bin, 0o755)
		for _, ch := range []string{"N", "A", "S", "t"} {
			_ = os.WriteFile(filepath.Join(dir, ch), nil, 0o644)
		}
		logPath := filepath.Join(dir, "calls.log")
		resetFlag := filepath.Join(dir, "reset-done")
		changeFlag := filepath.Join(dir, "mode-changed")
		beforeFile := filepath.Join(dir, "before.txt")
		afterFile := filepath.Join(dir, "after.txt")
		changeFile := filepath.Join(dir, "change.txt")
		_ = os.WriteFile(beforeFile, []byte(beforeModes), 0o644)
		_ = os.WriteFile(afterFile, []byte(afterModes), 0o644)
		if len(onChange) > 0 && onChange[0] != "" {
			_ = os.WriteFile(changeFile, []byte(onChange[0]), 0o644)
		}
		_ = os.WriteFile(filepath.Join(bin, "nvidia-smi"), []byte(fmt.Sprintf(`#!/bin/bash
echo "nvidia-smi $*" >> %q
if [ "$1" = "--query-gpu=index,ecc.mode.current,ecc.mode.pending,mig.mode.current,mig.mode.pending" ]; then
  if [ -f %q ]; then cat %q
  elif [ -f %q ] && [ -f %q ]; then cat %q
  else cat %q; fi
  printf '\n'
  exit 0
fi
if [ "$1" = "-i" ] && { [ "$3" = "-e" ] || [ "$3" = "-mig" ]; }; then touch %q; fi
if [ "$1" = "-r" ]; then touch %q; fi
exit 0
`, logPath, resetFlag, afterFile, changeFlag, changeFile, changeFile, beforeFile, changeFlag, resetFlag)), 0o755)
		_ = os.WriteFile(filepath.Join(bin, "systemctl"), []byte(fmt.Sprintf("#!/bin/bash\necho \"systemctl $*\" >> %q\n", logPath)), 0o755)
		_ = os.WriteFile(filepath.Join(bin, "lspci"), []byte("#!/bin/bash\nexit 1\n"), 0o755)
		cmd := exec.Command("bash", "-c", "set -u\n"+gpuModeReset+"\nprintf '%s' \"$mode_err\"")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("gpuModeReset exited with error: %v (%s)", err, out)
		}
		callsBytes, _ := os.ReadFile(logPath)
		return string(out), strings.Split(strings.TrimSpace(string(callsBytes)), "\n")
	}

	assertNoReset := func(t *testing.T, label string, calls []string) {
		t.Helper()
		for _, c := range calls {
			if strings.HasPrefix(c, "nvidia-smi -r") || strings.HasPrefix(c, "systemctl stop") {
				t.Fatalf("%s must not invoke %q (calls=%v)", label, c, calls)
			}
		}
	}

	// Run sequential per-call modes() outputs (Call 1, Call 2, Call 3, ...).
	runSeq := func(t *testing.T, seq ...string) (string, []string) {
		t.Helper()
		dir := t.TempDir()
		bin := filepath.Join(dir, "bin")
		_ = os.MkdirAll(bin, 0o755)
		for _, ch := range []string{"N", "A", "S", "t"} {
			_ = os.WriteFile(filepath.Join(dir, ch), nil, 0o644)
		}
		logPath := filepath.Join(dir, "calls.log")
		cntPath := filepath.Join(dir, "count")
		for idx, s := range seq {
			_ = os.WriteFile(filepath.Join(dir, fmt.Sprintf("seq-%d.txt", idx+1)), []byte(s), 0o644)
		}
		_ = os.WriteFile(filepath.Join(bin, "nvidia-smi"), []byte(fmt.Sprintf(`#!/bin/bash
echo "nvidia-smi $*" >> %q
if [ "$1" = "--query-gpu=index,ecc.mode.current,ecc.mode.pending,mig.mode.current,mig.mode.pending" ]; then
  n=$(cat %q 2>/dev/null || echo 0)
  n=$((n + 1))
  echo "$n" > %q
  f=%q/seq-"$n".txt
  if [ ! -f "$f" ]; then f=%q/seq-%d.txt; fi
  cat "$f"
  printf '\n'
  exit 0
fi
exit 0
`, logPath, cntPath, cntPath, dir, dir, len(seq))), 0o755)
		_ = os.WriteFile(filepath.Join(bin, "systemctl"), []byte(fmt.Sprintf("#!/bin/bash\necho \"systemctl $*\" >> %q\n", logPath)), 0o755)
		_ = os.WriteFile(filepath.Join(bin, "lspci"), []byte("#!/bin/bash\nexit 1\n"), 0o755)
		cmd := exec.Command("bash", "-c", "set -u\n"+gpuModeReset+"\nprintf '%s' \"$mode_err\"")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("runSeq exited with error: %v (%s)", err, out)
		}
		callsBytes, _ := os.ReadFile(logPath)
		return string(out), strings.Split(strings.TrimSpace(string(callsBytes)), "\n")
	}

	// Non-ECC / non-MIG consumer card reporting [Not Supported] / N/A must pass without reset or -e.
	errMsg, calls := runReset(t, "0, N/A, N/A, [Not Supported], [Not Supported]", "0, N/A, N/A, [Not Supported], [Not Supported]")
	if errMsg != "" {
		t.Fatalf("non-ECC/non-MIG card failed mode_err=%q calls=%v", errMsg, calls)
	}
	assertNoReset(t, "non-ECC/non-MIG card", calls)
	for _, c := range calls {
		if strings.Contains(c, " -e ") {
			t.Fatalf("non-ECC/non-MIG card unexpectedly ran %q (calls=%v)", c, calls)
		}
	}
	// Non-MIG workstation card (e.g. RTX A4000) shipping with GDDR6 ECC Disabled must pass without forcing -e 1 or reset.
	errMsg, calls = runReset(t, "0, Disabled, Disabled, [N/A], [N/A]", "0, Disabled, Disabled, [N/A], [N/A]")
	if errMsg != "" {
		t.Fatalf("workstation RTX A4000 (ecc Disabled, mig [N/A]) failed mode_err=%q calls=%v", errMsg, calls)
	}
	assertNoReset(t, "workstation RTX A4000", calls)
	for _, c := range calls {
		if strings.Contains(c, " -e ") {
			t.Fatalf("workstation card unexpectedly ran %q (calls=%v)", c, calls)
		}
	}
	// Multi-GPU workstation node: GPU 0 has pending ECC Enabled while GPU 1 is clean Disabled/Disabled.
	// Must clear pending via -e 0 ONLY on GPU 0, skip -e on GPU 1, never call -r, and pass.
	errMsg, calls = runReset(
		t,
		"0, Disabled, Enabled, [N/A], [N/A]\n1, Disabled, Disabled, [N/A], [N/A]",
		"0, Disabled, Disabled, [N/A], [N/A]\n1, Disabled, Disabled, [N/A], [N/A]",
		"0, Disabled, Disabled, [N/A], [N/A]\n1, Disabled, Disabled, [N/A], [N/A]",
	)
	if errMsg != "" {
		t.Fatalf("multi-GPU workstation pending ECC clear failed mode_err=%q calls=%v", errMsg, calls)
	}
	assertNoReset(t, "multi-GPU workstation pending ECC clear", calls)
	sawGpu0Ecc0 := false
	for _, c := range calls {
		if c == "nvidia-smi -i 0 -e 0" {
			sawGpu0Ecc0 = true
		}
		if c == "nvidia-smi -i 0 -e 1" || strings.HasPrefix(c, "nvidia-smi -i 1 -e ") {
			t.Fatalf("multi-GPU workstation clear unexpectedly ran %q (calls=%v)", c, calls)
		}
	}
	if !sawGpu0Ecc0 {
		t.Fatalf("expected nvidia-smi -i 0 -e 0 to clear pending ECC enable on GPU 0, calls=%v", calls)
	}
	// Non-MIG card with ECC Enabled and tenant-scheduled pending Disabled must revert via -e 1 without reset or -e 0.
	errMsg, calls = runReset(t, "0, Enabled, Disabled, [N/A], [N/A]", "0, Enabled, Enabled, [N/A], [N/A]", "0, Enabled, Enabled, [N/A], [N/A]")
	if errMsg != "" {
		t.Fatalf("non-MIG ECC-enabled pending-disable revert failed mode_err=%q calls=%v", errMsg, calls)
	}
	assertNoReset(t, "non-MIG ECC-enabled pending-disable revert", calls)
	sawEcc1 := false
	for _, c := range calls {
		if c == "nvidia-smi -i 0 -e 1" {
			sawEcc1 = true
		}
		if c == "nvidia-smi -i 0 -e 0" {
			t.Fatalf("non-MIG ECC-enabled pending-disable revert unexpectedly ran %q (calls=%v)", c, calls)
		}
	}
	if !sawEcc1 {
		t.Fatalf("expected nvidia-smi -i 0 -e 1 to revert pending ECC disable, calls=%v", calls)
	}
	// Fail-closed regression: if -e 1 fails on a non-MIG ECC-enabled card with pending Disabled,
	// gpuModeReset MUST NOT invoke nvidia-smi -r (which would commit ECC Disabled and silently pass).
	errMsg, calls = runReset(
		t,
		"0, Enabled, Disabled, [N/A], [N/A]",
		"0, Disabled, Disabled, [N/A], [N/A]", // what -r would produce if mistakenly called
	)
	if !strings.Contains(errMsg, "gpu 0: ecc Enabled (pending Disabled), mig [N/A] (pending [N/A])") {
		t.Fatalf("non-MIG failed -e 1 cancel must fail closed, got mode_err=%q (calls=%v)", errMsg, calls)
	}
	assertNoReset(t, "non-MIG failed -e 1 cancel", calls)
	// Empty nvidia-smi mode query output must fail closed rather than silently passing.
	if emptyErr, emptyCalls := runReset(t, "", ""); !strings.Contains(emptyErr, "no GPUs returned by nvidia-smi") {
		t.Fatalf("empty modes output should fail closed, got mode_err=%q", emptyErr)
	} else {
		assertNoReset(t, "empty modes output", emptyCalls)
	}
	// Transient empty Call 1 modes() must fail closed immediately without running nvidia-smi -r.
	if errMsg, calls = runSeq(t, "", "0, Enabled, Disabled, [N/A], [N/A]"); !strings.Contains(errMsg, "no GPUs returned by nvidia-smi") {
		t.Fatalf("transient empty call 1 should fail closed, got mode_err=%q", errMsg)
	} else {
		assertNoReset(t, "transient empty call 1", calls)
	}
	// Malformed/truncated rows in Call 1 (standalone or mixed with valid rows) and Call 3 must fail closed without -r.
	for _, tc := range []struct {
		name string
		seq  []string
	}{
		{"truncated Call 1 row", []string{"0, Enabled"}},
		{"mixed valid + truncated Call 1", []string{"0, Enabled, Enabled, Disabled, Disabled\n1, Enabled"}},
		{"non-numeric index Call 1", []string{"gpu0, Enabled, Enabled, Disabled, Disabled"}},
		{"truncated Call 3 row", []string{"0, Enabled, Enabled, Disabled, Disabled", "0, Enabled, Enabled, Disabled, Disabled", "0, Enabled"}},
		{"non-numeric index Call 3", []string{"0, Enabled, Enabled, Disabled, Disabled", "0, Enabled, Enabled, Disabled, Disabled", "*, a, b, c, d"}},
	} {
		gotErr, gotCalls := runSeq(t, tc.seq...)
		if !strings.Contains(gotErr, "malformed nvidia-smi mode row") {
			t.Fatalf("%s should fail closed as malformed, got mode_err=%q (calls=%v)", tc.name, gotErr, gotCalls)
		}
		assertNoReset(t, tc.name, gotCalls)
	}
	// Multi-GPU MIG-capable datacenter node: GPU 0 starts Disabled/Disabled (requires -e 1 then daemon stop -> -r -> daemon start);
	// GPU 1 is already Enabled/Enabled (must not be reset).
	errMsg, calls = runReset(
		t,
		"0, Disabled, Disabled, Disabled, Disabled\n1, Enabled, Enabled, Disabled, Disabled",
		"0, Enabled, Enabled, Disabled, Disabled\n1, Enabled, Enabled, Disabled, Disabled",
		"0, Disabled, Enabled, Disabled, Disabled\n1, Enabled, Enabled, Disabled, Disabled",
	)
	if errMsg != "" {
		t.Fatalf("multi-GPU DC ECC re-enable + reset failed mode_err=%q calls=%v", errMsg, calls)
	}
	ecc1Idx, stopIdx, resetIdx, startIdx := -1, -1, -1, -1
	for i, c := range calls {
		if c == "nvidia-smi -i 0 -e 1" && ecc1Idx < 0 {
			ecc1Idx = i
		}
		if strings.HasPrefix(c, "systemctl stop nvidia-fabricmanager.service nvidia-persistenced.service") && stopIdx < 0 {
			stopIdx = i
		}
		if c == "nvidia-smi -r -i 0" && resetIdx < 0 {
			resetIdx = i
		}
		if c == "nvidia-smi -r -i 1" {
			t.Fatalf("healthy DC GPU 1 should not be reset, calls=%v", calls)
		}
		if c == "systemctl start nvidia-persistenced.service" && startIdx < 0 {
			startIdx = i
		}
	}
	if ecc1Idx < 0 || stopIdx < 0 || resetIdx < 0 || startIdx < 0 || !(ecc1Idx < stopIdx && stopIdx < resetIdx && resetIdx < startIdx) {
		t.Fatalf("expected -i 0 -e 1 < daemon stop < nvidia-smi -r -i 0 < daemon start, got calls=%v", calls)
	}
	// DC MIG-disable flow: Enabled/Enabled -> -mig 0 -> Enabled/Disabled -> daemon stop -> -r -> daemon start -> Disabled/Disabled.
	errMsg, calls = runReset(
		t,
		"0, Enabled, Enabled, Enabled, Enabled",
		"0, Enabled, Enabled, Disabled, Disabled",
		"0, Enabled, Enabled, Enabled, Disabled",
	)
	if errMsg != "" {
		t.Fatalf("DC MIG-disable reset failed mode_err=%q calls=%v", errMsg, calls)
	}
	mig0Idx, stopIdx, resetIdx, startIdx := -1, -1, -1, -1
	for i, c := range calls {
		if c == "nvidia-smi -i 0 -mig 0" && mig0Idx < 0 {
			mig0Idx = i
		}
		if strings.HasPrefix(c, "systemctl stop nvidia-fabricmanager.service nvidia-persistenced.service") && stopIdx < 0 {
			stopIdx = i
		}
		if c == "nvidia-smi -r -i 0" && resetIdx < 0 {
			resetIdx = i
		}
		if c == "systemctl start nvidia-persistenced.service" && startIdx < 0 {
			startIdx = i
		}
	}
	if mig0Idx < 0 || stopIdx < 0 || resetIdx < 0 || startIdx < 0 || !(mig0Idx < stopIdx && stopIdx < resetIdx && resetIdx < startIdx) {
		t.Fatalf("expected -i 0 -mig 0 < daemon stop < nvidia-smi -r -i 0 < daemon start, got calls=%v", calls)
	}
	// Stuck pending ECC transition on non-MIG card must fail closed WITHOUT invoking -r or glob-expanding brackets.
	stuckErr, stuckCalls := runReset(t, "0, Disabled, Enabled, [Not Supported], [Not Supported]", "0, Disabled, Enabled, [Not Supported], [Not Supported]")
	if !strings.Contains(stuckErr, "gpu 0: ecc Disabled (pending Enabled), mig [Not Supported] (pending [Not Supported])") {
		t.Fatalf("unexpected stuck non-MIG mode_err=%q", stuckErr)
	}
	assertNoReset(t, "stuck non-MIG pending ECC", stuckCalls)
	// Stuck ECC Disabled on MIG-capable datacenter GPU (e.g. A100/H100) must attempt -e 1 and fail closed without -r.
	stuckDC, dcCalls := runReset(t, "0, Disabled, Disabled, Disabled, Disabled", "0, Disabled, Disabled, Disabled, Disabled")
	if !strings.Contains(stuckDC, "gpu 0: ecc Disabled, mig Disabled") {
		t.Fatalf("expected stuck datacenter ECC disabled to fail closed, got %q", stuckDC)
	}
	assertNoReset(t, "stuck DC ECC disabled", dcCalls)
	sawDCEcc1 := false
	for _, c := range dcCalls {
		if c == "nvidia-smi -i 0 -e 1" {
			sawDCEcc1 = true
		}
	}
	if !sawDCEcc1 {
		t.Fatalf("expected DC card to attempt nvidia-smi -i 0 -e 1, calls=%v", dcCalls)
	}
	// Stuck MIG Enabled, un-cancelled DC downgrades, and mismatched [N/A]/Disabled MIG rows must all fail closed WITHOUT -r.
	for _, tc := range []struct {
		name string
		row  string
	}{
		{"stuck MIG Enabled", "0, Enabled, Enabled, Enabled, Enabled"},
		{"DC failed -mig 0 cancel (pending MIG Enabled)", "0, Enabled, Enabled, Disabled, Enabled"},
		{"DC failed -e 1 cancel (pending ECC Disabled)", "0, Enabled, Disabled, Disabled, Disabled"},
		{"mismatched MIG N/A -> Disabled", "0, Disabled, Disabled, [N/A], Disabled"},
		{"mismatched MIG Disabled -> N/A", "0, Enabled, Enabled, Disabled, [N/A]"},
		{"mismatched MIG N/A -> Enabled", "0, Disabled, Disabled, [N/A], Enabled"},
	} {
		gotErr, gotCalls := runReset(t, tc.row, tc.row)
		if !strings.Contains(gotErr, "gpu 0:") {
			t.Fatalf("%s should fail closed, got mode_err=%q", tc.name, gotErr)
		}
		assertNoReset(t, tc.name, gotCalls)
	}
}
