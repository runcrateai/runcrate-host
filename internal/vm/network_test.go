package vm

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Lines as nft 1.0.9's `nft monitor` printed them on Ubuntu 24.04 during a
// `nft flush ruleset` and a blocklist update.
func TestFirewallEvent(t *testing.T) {
	for line, want := range map[string]bool{
		"delete table inet runcrate_host":                              true,
		"delete rule inet runcrate_host forward handle 28":             true,
		"delete chain ip filter DOCKER-USER":                           true,
		"add rule inet t1 c ip saddr @s drop":                          true,
		"delete element inet runcrate_host partner4 { 10.0.0.0/8 }":    true,
		"add element inet f2b-table addr-set-sshd { 1.2.3.4 }":         false,
		"delete element inet crowdsec crowdsec-blacklists { 5.6.7.8 }": false,
		"# new generation 55 by process 12309 (nft)":                   false,
		"": false,
	} {
		if got := firewallEvent(line); got != want {
			t.Errorf("firewallEvent(%q) = %v, want %v", line, got, want)
		}
	}
}

// From `nft -j list chains` on a host with Docker (iptables-nft), a
// default-drop nftables firewall and ours.
const chainsListing = `{"nftables": [{"metainfo": {"version": "1.0.9", "json_schema_version": 1}},
{"chain": {"family": "ip", "table": "filter", "name": "INPUT", "handle": 4, "type": "filter", "hook": "input", "prio": 0, "policy": "drop"}},
{"chain": {"family": "ip", "table": "filter", "name": "DOCKER", "handle": 6}},
{"chain": {"family": "inet", "table": "runcrate", "name": "input", "handle": 2, "type": "filter", "hook": "input", "prio": 0, "policy": "drop"}},
{"chain": {"family": "inet", "table": "runcrate", "name": "ports", "handle": 1}},
{"chain": {"family": "inet", "table": "runcrate", "name": "forward", "handle": 3, "type": "filter", "hook": "forward", "prio": 0, "policy": "accept"}},
{"chain": {"family": "inet", "table": "fw", "name": "fwd", "handle": 1, "type": "filter", "hook": "forward", "prio": 0, "policy": "drop"}},
{"chain": {"family": "inet", "table": "fw", "name": "out", "handle": 2, "type": "filter", "hook": "output", "prio": 0, "policy": "drop"}},
{"chain": {"family": "ip", "table": "filter", "name": "input", "handle": 9, "type": "filter", "hook": "input", "prio": 0, "policy": "drop"}},
{"chain": {"family": "ip6", "table": "fw6", "name": "in", "handle": 1, "type": "filter", "hook": "input", "prio": 0, "policy": "drop"}},
{"chain": {"family": "inet", "table": "runcrate_host", "name": "input", "handle": 5, "type": "filter", "hook": "input", "prio": -10, "policy": "drop"}}]}`

// Another table's default-drop input or forward chain drops our VMs'
// metadata requests and egress whatever our table accepts: those, and only
// those, get our accepts (iptables' own INPUT and FORWARD are allowThroughIptables').
func TestDropChains(t *testing.T) {
	got := dropChains([]byte(chainsListing))
	want := [][3]string{{"inet", "runcrate", "input"}, {"inet", "fw", "fwd"}, {"ip", "filter", "input"}}
	if len(got) != len(want) {
		t.Fatalf("dropChains = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("dropChains = %v, want %v", got, want)
		}
	}
}

type fakeNetRunner struct {
	calls           []string
	missing         bool
	failNftApply    bool
	errCmds         map[string]error
	table           []byte
	iptablesForward []byte
	iptablesNatPost []byte
	nftChains       []byte
	nftChainRules   map[string][]byte
}

func (f *fakeNetRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := name + " " + strings.Join(args, " ")
	f.calls = append(f.calls, cmd)
	if err, ok := f.errCmds[name]; ok {
		return nil, err
	}
	if name == "nft" && len(args) >= 2 && args[0] == "list" && args[1] == "table" {
		if f.missing {
			return nil, errors.New("No such file or directory")
		}
		return f.table, nil
	}
	if name == "nft" && len(args) >= 3 && args[0] == "-j" && args[1] == "list" && args[2] == "chains" {
		if len(f.nftChains) > 0 {
			return f.nftChains, nil
		}
		return []byte(`{"nftables":[]}`), nil
	}
	if name == "nft" && len(args) == 6 && args[0] == "-j" && args[1] == "list" && args[2] == "chain" {
		key := args[3] + " " + args[4] + " " + args[5]
		if body, ok := f.nftChainRules[key]; ok {
			return body, nil
		}
		return []byte(`{"nftables":[]}`), nil
	}
	if name == "iptables" && len(args) == 2 && args[0] == "-S" && args[1] == "FORWARD" {
		return f.iptablesForward, nil
	}
	if name == "iptables" && len(args) == 4 && args[0] == "-t" && args[1] == "nat" && args[2] == "-S" && args[3] == "POSTROUTING" {
		return f.iptablesNatPost, nil
	}
	if name == "iptables" && len(args) > 0 && args[0] == "-D" {
		return nil, errors.New("iptables: Bad rule")
	}
	return nil, nil
}

func (f *fakeNetRunner) RunInput(ctx context.Context, in []byte, name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, name+" "+strings.Join(args, " "))
	if name == "nft" {
		if f.failNftApply {
			return nil, errors.New("nft apply failed")
		}
		f.missing = false
		f.table = append([]byte(nil), in...)
	}
	return nil, nil
}

func TestReconcileFlushesConntrackOnRestore(t *testing.T) {
	_, subnet, _ := net.ParseCIDR("10.254.0.0/16")
	r := &fakeNetRunner{}
	n := &Network{Subnet: subnet, Run: r, Connected: func() []string { return []string{"192.0.2.0/24"} }}
	if err := n.apply(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.calls = nil
	// Steady state: no conntrack flush.
	if err := n.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, c := range r.calls {
		if strings.HasPrefix(c, "conntrack ") {
			t.Fatalf("unexpected conntrack flush in steady state: %v", r.calls)
		}
	}
	// Simulate partner `nft flush ruleset`: Reconcile restores table and flushes VM subnet conntrack flows.
	r.missing = true
	r.calls = nil
	if err := n.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	var gotSrc, gotDst bool
	for _, c := range r.calls {
		if c == "conntrack -D -s 10.254.0.0/16" {
			gotSrc = true
		}
		if c == "conntrack -D -d 10.254.0.0/16" {
			gotDst = true
		}
	}
	if !gotSrc || !gotDst {
		t.Fatalf("expected conntrack flush for 10.254.0.0/16 src & dst, got calls: %v", r.calls)
	}
}

func TestForwardGuardAllowsDockerAndMultiHostWhileIsolatingVMs(t *testing.T) {
	_, subnet, _ := net.ParseCIDR("10.254.0.0/16")
	root := t.TempDir()
	fwdFile := filepath.Join(root, "proc/sys/net/ipv4/ip_forward")
	if err := os.MkdirAll(filepath.Dir(fwdFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fwdFile, []byte("0"), 0o644); err != nil {
		t.Fatal(err)
	}

	ifaces := []string{"lo", "bond0", "rc-0"}
	r := &fakeNetRunner{
		iptablesForward: []byte("-P FORWARD ACCEPT\n-A FORWARD -i rc-+ -j ACCEPT\n-A FORWARD -o rc-+ -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT\n"),
		iptablesNatPost: []byte("-P POSTROUTING ACCEPT\n"),
		// Empty default-accept ip filter FORWARD created by iptables-nft probe must not trigger false positive.
		nftChains: []byte(`{"nftables":[{"chain":{"family":"ip","table":"filter","name":"FORWARD","hook":"forward","policy":"accept"}}]}`),
	}
	n := &Network{
		Subnet:        subnet,
		ForwardWasOff: true,
		Run:           r,
		ProcRoot:      root,
		Connected:     func() []string { return []string{"192.0.2.0/24"} },
		Interfaces:    func() []string { return ifaces },
	}

	// 1. Plain host with ForwardWasOff=true and no other forwarding stack keeps the trailing drop.
	if err := n.Setup(context.Background()); err != nil {
		t.Fatal(err)
	}
	// CVE-2026-157840 (ConfusedTCP): forged external ICMPv4 destination-unreachable
	// quoting 127.0.0.6 (inner src @th,160,32 or dst @th,192,32) must be dropped in
	// chain input BEFORE ct state established,related so neither remote peers nor
	// compromised rc-* guests can reach dual-stack host sockets.
	setupRs := string(r.table)
	inputIdx := strings.Index(setupRs, "\tchain input {")
	srcDropIdx := strings.Index(setupRs, `iifname != "lo" icmp type destination-unreachable @th,160,32 0x7f000006 drop`)
	dstDropIdx := strings.Index(setupRs, `iifname != "lo" icmp type destination-unreachable @th,192,32 0x7f000006 drop`)
	estIdx := strings.Index(setupRs, `iifname "rc-*" ct state established,related ct direction reply accept`)
	if inputIdx < 0 || srcDropIdx < 0 || dstDropIdx < 0 || estIdx < 0 ||
		srcDropIdx <= inputIdx || dstDropIdx <= inputIdx || srcDropIdx >= estIdx || dstDropIdx >= estIdx {
		t.Fatalf("ConfusedTCP drops must sit in chain input before established,related accept:\n%s", setupRs)
	}
	if !strings.Contains(setupRs, "\t\tdrop\n\t}\n\tchain postrouting") {
		t.Fatalf("expected trailing forward drop on plain host:\n%s", setupRs)
	}

	// 2. Docker starts later (creates docker0 bridge -> IN=docker0 OUT=bond0):
	// Reconcile detects docker0, lifts the trailing non-rc-* drop without flushing VM conntrack,
	// and preserves every rc-* VM isolation rule (including blocking rc-* -> docker0 subnet).
	ifaces = []string{"lo", "bond0", "docker0", "rc-0"}
	r.calls = nil
	if err := n.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	rs := string(r.table)
	if strings.Contains(rs, "\t\tdrop\n\t}\n\tchain postrouting") {
		t.Fatalf("trailing forward drop must be lifted once docker0 is present:\n%s", rs)
	}
	for _, want := range []string{
		`iifname "rc-*" oifname "rc-*" drop`,
		`iifname "rc-*" ip daddr @bogons4 drop`,
		`iifname "rc-*" ip daddr @partner4 drop`,
		`iifname "rc-*" accept`,
		`oifname "rc-*" ct state established,related ct direction reply accept`,
		`oifname "rc-*" drop`,
	} {
		if !strings.Contains(rs, want) {
			t.Fatalf("VM isolation rule %q missing after lifting non-rc-* drop:\n%s", want, rs)
		}
	}
	for _, c := range r.calls {
		if strings.HasPrefix(c, "conntrack ") {
			t.Fatalf("lifting trailing drop should not flush live VM conntrack: %v", r.calls)
		}
	}

	// 3. Steady-state Reconcile while Docker stays up does NOT reload nft or flush conntrack.
	r.calls = nil
	if err := n.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, c := range r.calls {
		if c == "nft -f -" || strings.HasPrefix(c, "conntrack ") {
			t.Fatalf("steady-state Reconcile should not reload nft or flush conntrack: %v", r.calls)
		}
	}

	// 4. Teardown does NOT disable net.ipv4.ip_forward while Docker is active.
	n.Teardown(context.Background())
	gotFwd, _ := os.ReadFile(fwdFile)
	if strings.TrimSpace(string(gotFwd)) != "1" {
		t.Fatalf("Teardown turned off ip_forward while docker0 was active: got %q", string(gotFwd))
	}

	// 5. Re-apply with Docker active, then remove docker0: Reconcile dynamically
	// re-arms the trailing drop (dropOther: false -> true) without flushing VM conntrack,
	// and Teardown restores ip_forward=0 on the plain host.
	if err := n.Setup(context.Background()); err != nil {
		t.Fatal(err)
	}
	ifaces = []string{"lo", "bond0", "rc-0"}
	r.calls = nil
	if err := n.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(r.table), "\t\tdrop\n\t}\n\tchain postrouting") {
		t.Fatalf("Reconcile should re-arm trailing forward drop once docker0 is removed:\n%s", string(r.table))
	}
	for _, c := range r.calls {
		if strings.HasPrefix(c, "conntrack ") {
			t.Fatalf("re-arming trailing drop should not flush live VM conntrack: %v", r.calls)
		}
	}
	n.Teardown(context.Background())
	gotFwd, _ = os.ReadFile(fwdFile)
	if strings.TrimSpace(string(gotFwd)) != "0" {
		t.Fatalf("Teardown should restore ip_forward=0 on plain host: got %q", string(gotFwd))
	}

	// 6. Setup rollback on nft apply failure: plain host resets ip_forward=0,
	// while a host with Docker keeps ip_forward=1 untouched.
	if err := os.WriteFile(fwdFile, []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	r.failNftApply = true
	ifaces = []string{"lo", "bond0", "docker0"}
	if err := n.Setup(context.Background()); err == nil {
		t.Fatal("expected Setup failure when nft apply fails")
	}
	gotFwd, _ = os.ReadFile(fwdFile)
	if strings.TrimSpace(string(gotFwd)) != "1" {
		t.Fatalf("Setup rollback should keep ip_forward=1 while docker0 is active: got %q", string(gotFwd))
	}
	ifaces = []string{"lo", "bond0"}
	if err := n.Setup(context.Background()); err == nil {
		t.Fatal("expected Setup failure when nft apply fails")
	}
	gotFwd, _ = os.ReadFile(fwdFile)
	if strings.TrimSpace(string(gotFwd)) != "0" {
		t.Fatalf("Setup rollback should restore ip_forward=0 on plain host: got %q", string(gotFwd))
	}
}

func TestOtherForwardingDetectors(t *testing.T) {
	ctx := context.Background()

	// Interfaces
	for _, yes := range [][]string{{"eth0", "docker0"}, {"bond0", "br-a1b2c3"}, {"eth0", "veth123"}, {"eth0", "cni0"}, {"eth0", "podman0"}, {"eth0", "virbr0"}, {"eth0", "tailscale0"}, {"eth0", "wg0"}, {"eth0", "kube-bridge"}} {
		if !hasOtherForwardingInterface(yes) {
			t.Errorf("hasOtherForwardingInterface(%v) = false, want true", yes)
		}
	}
	for _, no := range [][]string{{"lo", "bond0", "eth0", "eno1", "enp65s0f0", "ib0", "rc-0", "rc-1"}} {
		if hasOtherForwardingInterface(no) {
			t.Errorf("hasOtherForwardingInterface(%v) = true, want false", no)
		}
	}

	// iptables FORWARD
	if hasForeignIptablesForward([]byte("-P FORWARD ACCEPT\n-A FORWARD -i rc-+ -j ACCEPT\n-A FORWARD -o rc-+ -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT\n")) {
		t.Error("plain runcrate-only iptables FORWARD flagged as foreign")
	}
	if !hasForeignIptablesForward([]byte("-P FORWARD DROP\n-A FORWARD -i rc-+ -j ACCEPT\n")) {
		t.Error("FORWARD DROP policy not detected as foreign")
	}
	if !hasForeignIptablesForward([]byte("-P FORWARD ACCEPT\n-A FORWARD -j DOCKER-USER\n-A FORWARD -i rc-+ -j ACCEPT\n")) {
		t.Error("DOCKER-USER rule not detected as foreign")
	}

	// iptables nat POSTROUTING
	if hasForeignIptablesPostrouting([]byte("-P POSTROUTING ACCEPT\n")) {
		t.Error("empty POSTROUTING flagged as foreign")
	}
	if !hasForeignIptablesPostrouting([]byte("-P POSTROUTING ACCEPT\n-A POSTROUTING -s 172.17.0.0/16 ! -o docker0 -j MASQUERADE\n")) {
		t.Error("Docker MASQUERADE rule not detected as foreign")
	}

	// nftables foreign forward & postrouting chains
	r := &fakeNetRunner{
		nftChainRules: map[string][]byte{
			"inet filter forward":   []byte(`{"nftables":[{"chain":{"family":"inet","table":"filter","name":"forward","hook":"forward","policy":"accept"}}]}`),
			"inet runcrate forward": []byte(`{"nftables":[{"chain":{"family":"inet","table":"runcrate","name":"forward","hook":"forward","policy":"accept"}},{"rule":{"family":"inet","table":"runcrate","chain":"forward","handle":1,"comment":"runcrate-host"}}]}`),
			"inet netavark forward": []byte(`{"nftables":[{"chain":{"family":"inet","table":"netavark","name":"forward","hook":"forward","policy":"accept"}},{"rule":{"family":"inet","table":"netavark","chain":"forward","handle":2}}]}`),
			"inet nat postrouting":  []byte(`{"nftables":[{"chain":{"family":"inet","table":"nat","name":"postrouting","hook":"postrouting","policy":"accept"}}]}`),
			"inet podman post":      []byte(`{"nftables":[{"chain":{"family":"inet","table":"podman","name":"post","hook":"postrouting","policy":"accept"}},{"rule":{"family":"inet","table":"podman","chain":"post","handle":3}}]}`),
		},
	}
	n := &Network{Run: r}

	// Non-IPv4 families (ip6 from ip6tables/fail2ban, bridge from ebtables) must NOT disable IPv4 guard.
	if n.hasForeignNftForwarding(ctx, []byte(`{"nftables":[
		{"chain":{"family":"inet","table":"runcrate_host","name":"forward","hook":"forward","policy":"accept"}},
		{"chain":{"family":"ip","table":"filter","name":"FORWARD","hook":"forward","policy":"accept"}},
		{"chain":{"family":"ip","table":"nat","name":"POSTROUTING","hook":"postrouting","policy":"accept"}},
		{"chain":{"family":"ip6","table":"filter","name":"FORWARD","hook":"forward","policy":"accept"}},
		{"chain":{"family":"ip6","table":"fw6","name":"forward","hook":"forward","policy":"drop"}},
		{"chain":{"family":"bridge","table":"filter","name":"FORWARD","hook":"forward","policy":"accept"}}
	]}`)) {
		t.Error("ip6/bridge/empty iptables-nft chains should not be flagged as foreign IPv4 forwarding")
	}

	// Stock Debian/Ubuntu empty inet filter forward (policy accept), runcrate-tagged-only chain,
	// and empty inet nat postrouting must NOT disable IPv4 guard.
	if n.hasForeignNftForwarding(ctx, []byte(`{"nftables":[
		{"chain":{"family":"inet","table":"filter","name":"forward","hook":"forward","policy":"accept"}},
		{"chain":{"family":"inet","table":"runcrate","name":"forward","hook":"forward","policy":"accept"}},
		{"chain":{"family":"inet","table":"nat","name":"postrouting","hook":"postrouting","policy":"accept"}}
	]}`)) {
		t.Error("empty stock inet filter forward / tagged-only / empty postrouting should not be flagged as foreign")
	}

	// Real foreign chains ARE detected: policy drop, non-empty forward, non-empty native nft postrouting.
	if !n.hasForeignNftForwarding(ctx, []byte(`{"nftables":[{"chain":{"family":"ip","table":"filter","name":"FORWARD","hook":"forward","policy":"drop"}}]}`)) {
		t.Error("ip filter FORWARD policy drop not detected as foreign")
	}
	if !n.hasForeignNftForwarding(ctx, []byte(`{"nftables":[{"chain":{"family":"inet","table":"netavark","name":"forward","hook":"forward","policy":"accept"}}]}`)) {
		t.Error("non-empty netavark forward chain not detected as foreign")
	}
	if !n.hasForeignNftForwarding(ctx, []byte(`{"nftables":[{"chain":{"family":"inet","table":"podman","name":"post","hook":"postrouting","policy":"accept"}}]}`)) {
		t.Error("non-empty native nft postrouting chain not detected as foreign")
	}

	// Missing iptables/nft binaries fail closed safely without panicking.
	missingRunner := &fakeNetRunner{
		errCmds: map[string]error{
			"iptables": errors.New("executable file not found"),
			"nft":      errors.New("executable file not found"),
		},
	}
	missingNet := &Network{
		ForwardWasOff: true,
		Run:           missingRunner,
		Interfaces:    func() []string { return []string{"lo", "eth0"} },
	}
	if !missingNet.shouldDropNonRuncrateForward(ctx) {
		t.Error("missing iptables/nft binaries on plain host should keep trailing forward drop")
	}

	// sysctl.d precedence: /etc/sysctl.d overrides /usr/lib/sysctl.d; cross-key last-write-wins;
	// /etc/sysctl.d/99-sysctl.conf symlink to ../sysctl.conf is deduplicated so later 99-zz-*.conf wins.
	root := t.TempDir()
	for path, body := range map[string]string{
		"usr/lib/sysctl.d/99-forward.conf": "net.ipv4.conf.all.forwarding = 1\n",
		"etc/sysctl.d/99-forward.conf":     "net.ipv4.ip_forward = 0\n",
	} {
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if sysctlForwardEnabled(root) {
		t.Error("/etc/sysctl.d/99-forward.conf ip_forward=0 should override usr/lib conf.all.forwarding=1")
	}

	// Direct /etc/sysctl.conf (not symlinked) applies last.
	if err := os.WriteFile(filepath.Join(root, "etc/sysctl.conf"), []byte("# comment\nnet.ipv4.conf.all.forwarding = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !sysctlForwardEnabled(root) {
		t.Error("/etc/sysctl.conf net.ipv4.conf.all.forwarding = 1 should be detected")
	}

	// Debian/Ubuntu layout: /etc/sysctl.d/99-sysctl.conf -> ../sysctl.conf, overridden by 99-zz-disable.conf.
	if err := os.Symlink("../sysctl.conf", filepath.Join(root, "etc/sysctl.d/99-sysctl.conf")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "etc/sysctl.d/99-zz-disable.conf"), []byte("net.ipv4.ip_forward = 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if sysctlForwardEnabled(root) {
		t.Error("99-zz-disable.conf = 0 should win over 99-sysctl.conf -> ../sysctl.conf = 1")
	}
}
