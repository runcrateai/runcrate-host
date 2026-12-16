package vm

import (
	"context"
	"errors"
	"net"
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
	calls   []string
	missing bool
	table   []byte
}

func (f *fakeNetRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, name+" "+strings.Join(args, " "))
	if name == "nft" && len(args) >= 2 && args[0] == "list" && args[1] == "table" {
		if f.missing {
			return nil, errors.New("No such file or directory")
		}
		return f.table, nil
	}
	return nil, nil
}

func (f *fakeNetRunner) RunInput(ctx context.Context, in []byte, name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, name+" "+strings.Join(args, " "))
	if name == "nft" {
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
