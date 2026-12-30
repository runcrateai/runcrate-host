package vm

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/runcrateai/runcrate-host/internal/sysexec"
)

// MetadataIP is the link-local metadata address every VM sees.
const MetadataIP = "169.254.169.254"

// MetadataPort is where the agent's metadata server listens on the host. It
// is below 1024 so only root can bind it; the firewall redirects
// 169.254.169.254:80 from VMs to it and drops it from anywhere else.
const MetadataPort = 980

// Network gives each VM its own routed tap device with a /30: no shared L2
// between VMs, egress-only NAT to the internet, nothing toward the host, the
// partner's networks or other VMs except the metadata server.
type Network struct {
	Subnet        *net.IPNet
	ForwardWasOff bool
	// Blocked are extra destinations VMs may never reach (config
	// blocked_cidrs: management VLANs, BMC ranges).
	Blocked []string
	Run     sysexec.Runner
	// ProcRoot is "/" in production (sysctl writes go under proc/sys).
	ProcRoot string
	// Connected lists the host's own IPv4 networks; nil reads the host.
	Connected func() []string
	// Interfaces lists host network interface names; nil reads net.Interfaces().
	Interfaces func() []string

	mu        sync.Mutex
	applied   string // sha256 of `nft list table` right after our last apply
	partner   []string
	dropOther bool // whether the last applied ruleset included the trailing non-rc-* forward drop
}

// Slot addresses: host side .1, guest .2 of the slot's /30.
func (n *Network) Slot(slot int) (host, guest net.IP, err error) {
	ones, bits := n.Subnet.Mask.Size()
	if slot < 0 || slot >= 1<<(bits-ones)/4 {
		return nil, nil, fmt.Errorf("slot %d outside %s", slot, n.Subnet)
	}
	base := binary.BigEndian.Uint32(n.Subnet.IP.To4())
	h := make(net.IP, 4)
	g := make(net.IP, 4)
	binary.BigEndian.PutUint32(h, base+uint32(slot)*4+1)
	binary.BigEndian.PutUint32(g, base+uint32(slot)*4+2)
	return h, g, nil
}

// MaxSlots is how many VMs the subnet holds.
func (n *Network) MaxSlots() int {
	ones, bits := n.Subnet.Mask.Size()
	return 1 << (bits - ones) / 4
}

// bogons are destinations VMs may never reach: private, shared, loopback,
// link-local, documentation, benchmark, multicast and reserved ranges. The
// metadata server is reached by redirect before routing, so it isn't
// affected.
var bogons = []string{
	"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16",
	"172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24", "192.168.0.0/16", "198.18.0.0/15",
	"198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4",
}

// Ruleset is the nftables table for the given partner networks (the host's
// own connected networks, its gateway and configured extras). It only ever
// matches our rc-* interfaces, except for the optional forwarding guard and
// the CVE-2026-157840 (ConfusedTCP) forged-ICMP drop on non-loopback input.
func (n *Network) Ruleset(partner []string) string {
	return n.ruleset(partner, n.ForwardWasOff)
}

func (n *Network) ruleset(partner []string, dropOther bool) string {
	var b strings.Builder
	b.WriteString("table inet runcrate_host\ndelete table inet runcrate_host\n")
	b.WriteString("table inet runcrate_host {\n")
	fmt.Fprintf(&b, "\tset bogons4 {\n\t\ttype ipv4_addr\n\t\tflags interval\n\t\tauto-merge\n\t\telements = { %s }\n\t}\n", strings.Join(bogons, ", "))
	b.WriteString("\tset partner4 {\n\t\ttype ipv4_addr\n\t\tflags interval\n\t\tauto-merge\n")
	if len(partner) > 0 {
		fmt.Fprintf(&b, "\t\telements = { %s }\n", strings.Join(partner, ", "))
	}
	b.WriteString("\t}\n")
	fmt.Fprintf(&b, `	chain antispoof {
		type filter hook prerouting priority raw; policy accept;
		iifname "rc-*" meta nfproto ipv6 drop
		iifname "rc-*" fib saddr . iif oif missing drop
		iifname "rc-*" ip saddr != %[3]s drop
	}
	chain prerouting {
		type nat hook prerouting priority dstnat; policy accept;
		iifname "rc-*" ip daddr %[1]s tcp dport 80 redirect to :%[2]d
	}
	chain input {
		type filter hook input priority filter - 10; policy accept;
		iifname != "lo" icmp type destination-unreachable @th,160,32 0x7f000006 drop
		iifname != "lo" icmp type destination-unreachable @th,192,32 0x7f000006 drop
		iifname "rc-*" tcp dport %[2]d ct original ip daddr %[1]s accept
		iifname "rc-*" ct state established,related ct direction reply accept
		iifname "rc-*" drop
		tcp dport %[2]d drop
	}
	chain forward {
		type filter hook forward priority filter - 10; policy accept;
		iifname "rc-*" oifname "rc-*" drop
		iifname "rc-*" meta nfproto ipv6 drop
		oifname "rc-*" meta nfproto ipv6 drop
		iifname "rc-*" ip daddr @bogons4 drop
		iifname "rc-*" ip daddr @partner4 drop
		iifname "rc-*" accept
		oifname "rc-*" ct state established,related ct direction reply accept
		oifname "rc-*" drop
`, MetadataIP, MetadataPort, n.Subnet)
	if dropOther {
		// Forwarding was off before we turned it on for our VMs and no other
		// container/VM/firewall forwarding stack is active on this host: keep
		// the host from routing anything else.
		b.WriteString("\t\tdrop\n")
	}
	fmt.Fprintf(&b, `	}
	chain postrouting {
		type nat hook postrouting priority srcnat; policy accept;
		ip saddr %s oifname != "rc-*" masquerade
	}
}
`, n.Subnet)
	return b.String()
}

func (n *Network) sysctl(key, val string) error {
	p := filepath.Join(n.ProcRoot, "proc/sys", strings.ReplaceAll(key, ".", "/"))
	return os.WriteFile(p, []byte(val), 0o644)
}

// partnerNets is every IPv4 network the host is on (other than our taps),
// its default gateways, and the configured extras, deduplicated.
func (n *Network) partnerNets() []string {
	var nets []string
	if n.Connected != nil {
		nets = n.Connected()
	} else {
		nets = hostNetworks(n.ProcRoot)
	}
	nets = append(nets, n.Blocked...)
	seen := map[string]bool{}
	var out []string
	for _, c := range nets {
		_, ipn, err := net.ParseCIDR(c)
		if err != nil || ipn.IP.To4() == nil || ipn.String() == "0.0.0.0/0" || n.Subnet.Contains(ipn.IP) {
			continue
		}
		if !seen[ipn.String()] {
			seen[ipn.String()] = true
			out = append(out, ipn.String())
		}
	}
	sort.Strings(out)
	return out
}

// hostNetworks reads the host's IPv4 networks and default gateways.
func hostNetworks(procRoot string) []string {
	var out []string
	ifs, _ := net.Interfaces()
	for _, i := range ifs {
		if strings.HasPrefix(i.Name, "rc-") || i.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok && ipn.IP.To4() != nil {
				out = append(out, (&net.IPNet{IP: ipn.IP.Mask(ipn.Mask), Mask: ipn.Mask}).String())
			}
		}
	}
	// Default gateways from /proc/net/route (hex, little endian).
	if f, err := os.Open(filepath.Join(procRoot, "proc/net/route")); err == nil {
		defer f.Close()
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			fs := strings.Fields(sc.Text())
			if len(fs) < 3 || fs[1] != "00000000" || strings.HasPrefix(fs[0], "rc-") {
				continue
			}
			v, err := strconv.ParseUint(fs[2], 16, 32)
			if err != nil || v == 0 {
				continue
			}
			ip := make(net.IP, 4)
			binary.LittleEndian.PutUint32(ip, uint32(v))
			out = append(out, ip.String()+"/32")
		}
	}
	return out
}

// Setup installs the firewall, then turns on forwarding. Idempotent.
func (n *Network) Setup(ctx context.Context) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.dropLANProbe(ctx) // left by an agent that died mid-benchmark
	dropOther := n.shouldDropNonRuncrateForward(ctx)
	if err := n.applyWith(ctx, n.partnerNets(), dropOther); err != nil {
		if dropOther {
			_ = n.sysctl("net.ipv4.ip_forward", "0")
		}
		return err
	}
	if err := n.sysctl("net.ipv4.ip_forward", "1"); err != nil {
		return fmt.Errorf("enable forwarding: %w", err)
	}
	return nil
}

func (n *Network) apply(ctx context.Context) error {
	return n.applyWith(ctx, n.partnerNets(), n.shouldDropNonRuncrateForward(ctx))
}

func (n *Network) applyWith(ctx context.Context, partner []string, dropOther bool) error {
	if _, err := n.Run.RunInput(ctx, []byte(n.ruleset(partner, dropOther)), "nft", "-f", "-"); err != nil {
		return fmt.Errorf("firewall: %w", err)
	}
	out, err := n.Run.Run(ctx, "nft", "list", "table", "inet", "runcrate_host")
	if err != nil {
		return fmt.Errorf("firewall: %w", err)
	}
	n.applied, n.partner, n.dropOther = digest(out), partner, dropOther
	n.allowThroughIptables(ctx)
	n.allowThroughForeignNft(ctx)
	return nil
}

func digest(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

// Reconcile re-applies the firewall when someone flushed or changed it (a
// partner's `systemctl restart nftables` runs `flush ruleset`), when the
// host's networks changed, or when another forwarding stack (such as Docker)
// starts or stops on a host that originally had ip_forward off. If it can't,
// every VM is cut off the network until it can. Call it on every
// FirewallChanges signal and every few seconds.
func (n *Network) Reconcile(ctx context.Context) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	out, err := n.Run.Run(ctx, "nft", "list", "table", "inet", "runcrate_host")
	tableChanged := err != nil || digest(out) != n.applied
	partner := n.partnerNets()
	dropOther := n.shouldDropNonRuncrateForward(ctx)
	if !tableChanged && dropOther == n.dropOther && strings.Join(partner, ",") == strings.Join(n.partner, ",") {
		n.allowThroughIptables(ctx)
		n.allowThroughForeignNft(ctx)
		return nil
	}
	if err := n.applyWith(ctx, partner, dropOther); err != nil {
		n.cutVMs(ctx)
		return fmt.Errorf("firewall missing and can't be restored, VMs cut off: %w", err)
	}
	if tableChanged {
		n.flushConntrack(ctx)
	}
	n.restoreVMs(ctx)
	return nil
}

// flushConntrack clears best-effort conntrack flows involving the VM subnet
// after the firewall table was flushed or altered, so no connection opened
// during the gap survives the reload.
func (n *Network) flushConntrack(ctx context.Context) {
	if n.Subnet == nil {
		return
	}
	cidr := n.Subnet.String()
	_, _ = n.Run.Run(ctx, "conntrack", "-D", "-s", cidr)
	_, _ = n.Run.Run(ctx, "conntrack", "-D", "-d", cidr)
}

// FirewallChanges signals nftables changes on the host (`nft monitor`), so a
// flush is repaired at once rather than on the next tick. Signals coalesce;
// the channel closes when the monitor exits (call it again later).
func FirewallChanges(ctx context.Context) <-chan struct{} {
	ch := make(chan struct{}, 1)
	args := []string{"nft", "monitor"}
	// Line-buffer nft's stdout in case its build doesn't flush each event
	// on a pipe.
	if p, err := exec.LookPath("stdbuf"); err == nil {
		args = append([]string{p, "-oL"}, args...)
	}
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	out, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		close(ch)
		return ch
	}
	go func() {
		defer close(ch)
		sc := bufio.NewScanner(out)
		// A large set (a fail2ban or CrowdSec blocklist) prints long lines.
		sc.Buffer(make([]byte, 64<<10), 16<<20)
		for sc.Scan() {
			if !firewallEvent(sc.Text()) {
				continue
			}
			select {
			case ch <- struct{}{}:
			default:
			}
		}
		_ = cmd.Process.Kill() // a scan error leaves it blocked on the pipe
		_ = cmd.Wait()
	}()
	return ch
}

// firewallEvent reports whether an `nft monitor` line may have changed our
// firewall. Element updates in other tables' sets (a fail2ban or CrowdSec
// blocklist churning) and generation comments don't; a flush shows up as
// delete rule, chain, set and table lines.
func firewallEvent(line string) bool {
	if strings.HasPrefix(line, "#") || strings.TrimSpace(line) == "" {
		return false
	}
	if strings.HasPrefix(line, "add element ") || strings.HasPrefix(line, "delete element ") {
		return strings.Contains(line, " runcrate_host ")
	}
	return true
}

func (n *Network) taps() []string {
	var out []string
	ifs, _ := net.Interfaces()
	for _, i := range ifs {
		if strings.HasPrefix(i.Name, "rc-") {
			out = append(out, i.Name)
		}
	}
	return out
}

func (n *Network) cutVMs(ctx context.Context) {
	for _, t := range n.taps() {
		_, _ = n.Run.Run(ctx, "ip", "link", "set", "dev", t, "down")
	}
}

func (n *Network) restoreVMs(ctx context.Context) {
	for _, t := range n.taps() {
		_, _ = n.Run.Run(ctx, "ip", "link", "set", "dev", t, "up")
	}
}

// allowThroughIptables: Docker and ufw set iptables FORWARD (and ufw INPUT)
// policies to DROP, which would drop VM egress and metadata requests in
// their chains even though ours accept them. Insert narrow accepts for rc-*
// (our nft drops still apply first). Re-checked on every reconcile, since
// `ufw reload` and Docker restarts rewrite those chains.
func (n *Network) allowThroughIptables(ctx context.Context) {
	if _, err := n.Run.Run(ctx, "iptables", "-S", "FORWARD"); err != nil {
		return // no iptables on this host
	}
	for chain, rules := range iptablesRules {
		// Inserted whatever the policy is now: Docker or ufw may switch it
		// to DROP later.
		for _, rule := range rules {
			if _, err := n.Run.Run(ctx, "iptables", append([]string{"-C", chain}, rule...)...); err == nil {
				continue
			}
			_, _ = n.Run.Run(ctx, "iptables", append([]string{"-I", chain, "1"}, rule...)...)
		}
	}
}

var iptablesRules = map[string][][]string{
	"FORWARD": {
		{"-i", "rc-+", "-j", "ACCEPT"},
		{"-o", "rc-+", "-m", "conntrack", "--ctstate", "RELATED,ESTABLISHED", "-j", "ACCEPT"},
	},
	"INPUT": {
		{"-i", "rc-+", "-p", "tcp", "--dport", strconv.Itoa(MetadataPort), "-j", "ACCEPT"},
	},
}

// AddTap creates a VM's tap device owned by user (so an unprivileged QEMU
// can open it), replacing any older one.
func (n *Network) AddTap(ctx context.Context, name string, slot int, user string) error {
	host, _, err := n.Slot(slot)
	if err != nil {
		return err
	}
	n.DelTap(ctx, name)
	args := []string{"tuntap", "add", "dev", name, "mode", "tap"}
	if user != "" {
		args = append(args, "user", user)
	}
	if _, err := n.Run.Run(ctx, "ip", args...); err != nil {
		return err
	}
	_ = n.sysctl("net.ipv6.conf."+name+".disable_ipv6", "1")
	_ = n.sysctl("net.ipv4.conf."+name+".rp_filter", "1")
	_ = n.sysctl("net.ipv4.conf."+name+".accept_local", "0")
	if _, err := n.Run.Run(ctx, "ip", "addr", "replace", host.String()+"/30", "dev", name); err != nil {
		return err
	}
	_, err = n.Run.Run(ctx, "ip", "link", "set", "dev", name, "up")
	return err
}

// DelTap removes a VM's tap device (missing is fine).
func (n *Network) DelTap(ctx context.Context, name string) {
	_, _ = n.Run.Run(ctx, "ip", "link", "del", "dev", name)
}

// CutTaps sets every VM tap down. It runs whenever the agent stops (the
// unit's ExecStopPost), so while nothing re-applies the firewall the VMs
// have no network at all; the agent brings the taps back up on start.
func (n *Network) CutTaps(ctx context.Context) error {
	var errs []error
	for _, t := range n.taps() {
		if _, err := n.Run.Run(ctx, "ip", "link", "set", "dev", t, "down"); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", t, err))
		}
	}
	return errors.Join(errs...)
}

// UpTap sets a VM's tap up again after the agent restarted.
func (n *Network) UpTap(ctx context.Context, name string) error {
	_, err := n.Run.Run(ctx, "ip", "link", "set", "dev", name, "up")
	return err
}

// Teardown removes everything Setup and AddTap made. Used by uninstall.
func (n *Network) Teardown(ctx context.Context) {
	n.dropLANProbe(ctx)
	for _, t := range n.taps() {
		n.DelTap(ctx, t)
	}
	if n.shouldDropNonRuncrateForward(ctx) {
		_ = n.sysctl("net.ipv4.ip_forward", "0")
	}
	_, _ = n.Run.Run(ctx, "nft", "delete", "table", "inet", "runcrate_host")
	n.removeForeignNft(ctx)
	for chain, rules := range iptablesRules {
		for _, rule := range rules {
			for {
				if _, err := n.Run.Run(ctx, "iptables", append([]string{"-D", chain}, rule...)...); err != nil {
					break
				}
			}
		}
	}
}

// shouldDropNonRuncrateForward reports whether runcrate_host's forward chain
// should append a trailing drop for non-rc-* traffic (and whether Teardown may
// disable net.ipv4.ip_forward). Even when ip_forward was off at initial
// registration, installing Docker, container runtimes, hypervisors, VPN
// routers, or another host firewall afterward must not have its forwarded
// traffic silently dropped by runcrate_host's priority filter - 10 chain.
func (n *Network) shouldDropNonRuncrateForward(ctx context.Context) bool {
	if !n.ForwardWasOff {
		return false
	}
	return !n.hostForwardsOtherTraffic(ctx)
}

func (n *Network) hostForwardsOtherTraffic(ctx context.Context) bool {
	if hasOtherForwardingInterface(n.hostInterfaceNames()) {
		return true
	}
	if n.Run != nil {
		if out, err := n.Run.Run(ctx, "iptables", "-S", "FORWARD"); err == nil && hasForeignIptablesForward(out) {
			return true
		}
		if out, err := n.Run.Run(ctx, "iptables", "-t", "nat", "-S", "POSTROUTING"); err == nil && hasForeignIptablesPostrouting(out) {
			return true
		}
		if listing, err := n.Run.Run(ctx, "nft", "-j", "list", "chains"); err == nil && n.hasForeignNftForwarding(ctx, listing) {
			return true
		}
	}
	if n.ProcRoot != "" && sysctlForwardEnabled(n.ProcRoot) {
		return true
	}
	return false
}

func (n *Network) hostInterfaceNames() []string {
	if n.Interfaces != nil {
		return n.Interfaces()
	}
	ifs, _ := net.Interfaces()
	out := make([]string, 0, len(ifs))
	for _, i := range ifs {
		out = append(out, i.Name)
	}
	return out
}

// otherForwardingPrefixes names container, hypervisor, and VPN tunnel
// interfaces whose forwarded traffic relies on host IPv4 forwarding.
var otherForwardingPrefixes = []string{
	"docker", "br-", "podman", "cni", "flannel", "cali", "cilium",
	"nerdctl", "virbr", "lxcbr", "lxdbr", "incusbr", "vmbr", "veth",
	"tailscale", "wg",
}

var otherForwardingExact = map[string]bool{
	"kube-bridge": true,
	"weave":       true,
}

func hasOtherForwardingInterface(names []string) bool {
	for _, raw := range names {
		name := strings.ToLower(strings.TrimSpace(raw))
		if name == "" || name == "lo" || strings.HasPrefix(name, "rc-") {
			continue
		}
		if otherForwardingExact[name] {
			return true
		}
		for _, p := range otherForwardingPrefixes {
			if strings.HasPrefix(name, p) {
				return true
			}
		}
	}
	return false
}

// hasForeignIptablesForward reports whether `iptables -S FORWARD` shows a
// non-ACCEPT default policy (Docker, ufw, partner firewall) or any rule other
// than runcrate-host's own narrow rc-+ accepts.
func hasForeignIptablesForward(out []byte) bool {
	sc := bufio.NewScanner(strings.NewReader(string(out)))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line == "-P FORWARD ACCEPT" {
			continue
		}
		if strings.HasPrefix(line, "-P FORWARD ") {
			return true
		}
		if strings.HasPrefix(line, "-A FORWARD ") {
			if !isRuncrateIptablesForwardRule(strings.Fields(line)) {
				return true
			}
		}
	}
	return false
}

func isRuncrateIptablesForwardRule(fields []string) bool {
	// Match our exact allowThroughIptables FORWARD rules:
	//   -A FORWARD -i rc-+ -j ACCEPT
	//   -A FORWARD -o rc-+ -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT
	if len(fields) == 6 &&
		fields[0] == "-A" && fields[1] == "FORWARD" &&
		fields[2] == "-i" && fields[3] == "rc-+" &&
		fields[4] == "-j" && fields[5] == "ACCEPT" {
		return true
	}
	if len(fields) == 10 &&
		fields[0] == "-A" && fields[1] == "FORWARD" &&
		fields[2] == "-o" && fields[3] == "rc-+" &&
		fields[4] == "-m" && fields[5] == "conntrack" &&
		fields[6] == "--ctstate" && (fields[7] == "RELATED,ESTABLISHED" || fields[7] == "ESTABLISHED,RELATED") &&
		fields[8] == "-j" && fields[9] == "ACCEPT" {
		return true
	}
	return false
}

// hasForeignIptablesPostrouting reports whether `iptables -t nat -S POSTROUTING`
// holds any NAT rule (runcrate-host does its own masquerading in nftables, so
// any rule here belongs to Docker, libvirt, or another NAT stack).
func hasForeignIptablesPostrouting(out []byte) bool {
	sc := bufio.NewScanner(strings.NewReader(string(out)))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "-A POSTROUTING ") {
			return true
		}
	}
	return false
}

// hasForeignNftForwarding reports whether another IPv4-affecting nftables
// table (ip or inet) actively controls forwarding or NAT postrouting:
//   - a foreign forward chain with a non-accept policy (e.g. policy drop), or
//   - a foreign forward chain (other than iptables-nft's ip filter FORWARD,
//     already inspected via iptables -S FORWARD) that contains at least one
//     non-runcrate rule, or
//   - a foreign postrouting chain (other than iptables-nft's ip nat
//     POSTROUTING, already inspected via iptables -t nat -S POSTROUTING) that
//     contains at least one non-runcrate rule.
//
// Ignores ip6/bridge/arp/netdev chains and empty default-accept forward chains
// such as Debian/Ubuntu's stock /etc/nftables.conf.
func (n *Network) hasForeignNftForwarding(ctx context.Context, listing []byte) bool {
	for _, o := range parseNft(listing) {
		c := o.Chain
		if c == nil || c.Table == "runcrate_host" {
			continue
		}
		if c.Family != "ip" && c.Family != "inet" {
			continue
		}
		switch c.Hook {
		case "forward":
			if c.Policy != "accept" {
				return true
			}
			if iptablesChain(c.Family, c.Table, c.Name) {
				continue
			}
		case "postrouting":
			if c.Family == "ip" && c.Table == "nat" && c.Name == "POSTROUTING" {
				continue
			}
		default:
			continue
		}
		if n.Run == nil {
			continue
		}
		out, err := n.Run.Run(ctx, "nft", "-j", "list", "chain", c.Family, c.Table, c.Name)
		if err == nil && chainHasForeignRule(out) {
			return true
		}
	}
	return false
}

func chainHasForeignRule(out []byte) bool {
	for _, o := range parseNft(out) {
		if o.Rule != nil && o.Rule.Comment != foreignTag {
			return true
		}
	}
	return false
}

// sysctlForwardEnabled reads persistent sysctl configuration under root
// following systemd-sysctl(8) override precedence (/etc/sysctl.d > /run/sysctl.d
// > /usr/lib/sysctl.d > /lib/sysctl.d, sorted by basename, plus /etc/sysctl.conf
// if not already covered by a symlink such as /etc/sysctl.d/99-sysctl.conf)
// and reports whether IPv4 forwarding is explicitly configured on.
func sysctlForwardEnabled(root string) bool {
	dirs := []string{
		filepath.Join(root, "etc/sysctl.d"),
		filepath.Join(root, "run/sysctl.d"),
		filepath.Join(root, "usr/lib/sysctl.d"),
		filepath.Join(root, "lib/sysctl.d"),
	}
	byName := map[string]string{}
	for _, dir := range dirs {
		ents, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range ents {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".conf") {
				continue
			}
			if _, exists := byName[e.Name()]; !exists {
				byName[e.Name()] = filepath.Join(dir, e.Name())
			}
		}
	}
	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	sort.Strings(names)
	files := make([]string, 0, len(names)+1)
	for _, name := range names {
		files = append(files, byName[name])
	}
	sysctlConf := filepath.Join(root, "etc/sysctl.conf")
	if confInfo, err := os.Stat(sysctlConf); err == nil {
		alreadyCovered := false
		for _, f := range files {
			if fi, err := os.Stat(f); err == nil && os.SameFile(fi, confInfo) {
				alreadyCovered = true
				break
			}
		}
		if !alreadyCovered {
			files = append(files, sysctlConf)
		}
	}

	var forward string
	for _, path := range files {
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(strings.NewReader(string(b)))
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
				continue
			}
			k, v, ok := strings.Cut(line, "=")
			if !ok {
				continue
			}
			key := strings.TrimLeft(strings.TrimSpace(k), "-")
			key = strings.ReplaceAll(key, "/", ".")
			val := strings.TrimSpace(v)
			switch key {
			case "net.ipv4.ip_forward", "net.ipv4.conf.all.forwarding":
				forward = val
			}
		}
	}
	return forward == "1"
}

// foreignTag marks the rules allowThroughForeignNft puts in other tables.
const foreignTag = "runcrate-host"

// foreignRules, by hook: the same narrow accepts as iptablesRules. Ours runs
// first (priority filter - 10) and has already dropped everything else from
// rc-*.
var foreignRules = map[string][]string{
	"input":   {fmt.Sprintf(`iifname "rc-*" tcp dport %d accept`, MetadataPort)},
	"forward": {`iifname "rc-*" accept`, `oifname "rc-*" ct state established,related accept`},
}

// nftObject is one entry of `nft -j list ...`.
type nftObject struct {
	Chain *struct {
		Family, Table, Name, Hook, Policy string
	} `json:"chain"`
	Rule *struct {
		Family, Table, Chain, Comment string
		Handle                        int
	} `json:"rule"`
}

func parseNft(b []byte) []nftObject {
	var out struct {
		Nftables []nftObject `json:"nftables"`
	}
	_ = json.Unmarshal(b, &out)
	return out.Nftables
}

// iptablesChain reports whether a chain is iptables-nft's own built-in
// INPUT or FORWARD, which allowThroughIptables covers.
func iptablesChain(family, table, name string) bool {
	return family == "ip" && table == "filter" && (name == "INPUT" || name == "FORWARD")
}

// dropChains lists other tables' IPv4 input and forward base chains whose
// policy is drop (a partner's own nftables firewall): their drop applies to
// our VMs' traffic too, whatever our table accepts.
func dropChains(listing []byte) [][3]string {
	var out [][3]string
	for _, o := range parseNft(listing) {
		c := o.Chain
		if c == nil || c.Policy != "drop" || foreignRules[c.Hook] == nil || c.Table == "runcrate_host" {
			continue
		}
		if c.Family == "inet" || (c.Family == "ip" && !iptablesChain(c.Family, c.Table, c.Name)) {
			out = append(out, [3]string{c.Family, c.Table, c.Name})
		}
	}
	return out
}

// allowThroughForeignNft puts foreignRules at the top of every chain
// dropChains finds, once (tagged). Re-checked on every reconcile, since the
// partner reloading their firewall removes them.
func (n *Network) allowThroughForeignNft(ctx context.Context) {
	listing, err := n.Run.Run(ctx, "nft", "-j", "list", "chains")
	if err != nil {
		return
	}
	for _, c := range dropChains(listing) {
		out, err := n.Run.Run(ctx, "nft", "-j", "list", "chain", c[0], c[1], c[2])
		if err != nil {
			continue
		}
		var hook string
		var tagged []int
		for _, o := range parseNft(out) {
			if o.Chain != nil {
				hook = o.Chain.Hook
			}
			if o.Rule != nil && o.Rule.Comment == foreignTag {
				tagged = append(tagged, o.Rule.Handle)
			}
		}
		want := foreignRules[hook]
		if len(tagged) == len(want) {
			continue
		}
		var script strings.Builder
		for _, h := range tagged {
			fmt.Fprintf(&script, "delete rule %s %s %s handle %d\n", c[0], c[1], c[2], h)
		}
		// Inserted last first, so they end up in order at the top.
		for i := len(want) - 1; i >= 0; i-- {
			fmt.Fprintf(&script, "insert rule %s %s %s %s comment %q\n", c[0], c[1], c[2], want[i], foreignTag)
		}
		_, _ = n.Run.RunInput(ctx, []byte(script.String()), "nft", "-f", "-")
	}
}

// removeForeignNft deletes every rule allowThroughForeignNft added.
func (n *Network) removeForeignNft(ctx context.Context) {
	listing, err := n.Run.Run(ctx, "nft", "-j", "list", "ruleset")
	if err != nil {
		return
	}
	for _, o := range parseNft(listing) {
		if r := o.Rule; r != nil && r.Comment == foreignTag && r.Table != "runcrate_host" {
			_, _ = n.Run.Run(ctx, "nft", "delete", "rule", r.Family, r.Table, r.Chain, "handle", strconv.Itoa(r.Handle))
		}
	}
}
