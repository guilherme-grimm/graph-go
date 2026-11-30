package docker

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	"go.uber.org/zap"
)

// selfContext describes where graph-go itself runs, so each container can be
// reached at an address that works from there. NewDockerDiscovery detects it
// at startup; Discover refreshes Networks on every pass.
type selfContext struct {
	// InContainer is true when graph-go runs inside a container.
	InContainer bool
	// ContainerID is graph-go's own container, when it could be identified.
	// It is skipped during discovery.
	ContainerID string
	// Networks maps each network graph-go's container is attached to onto
	// that network's gateway (the host, as seen from the container).
	Networks map[string]netip.Addr
	// RemoteHost is DOCKER_HOST's host when it's a non-local host name and
	// graph-go's own container wasn't found. Every pass then re-classifies
	// it (classifyRemote): a container on the daemon (a socket proxy, whose
	// networks graph-go shares), a foreign daemon, or unknown when the daemon
	// can't be asked.
	RemoteHost string
	// Foreign is true when graph-go runs in a container the daemon doesn't
	// know, e.g. a docker:dind box or a CI job reaching a dind service over
	// DOCKER_HOST. Gateways and shared networks don't apply then.
	Foreign bool
	// DaemonHost and DaemonLocal say where the daemon runs, when Foreign.
	// DaemonHost is where its published ports are reached: DOCKER_HOST's
	// host, or 127.0.0.1 when DaemonLocal. Empty when no IPv4 host can be
	// used.
	DaemonHost string
	// DaemonLocal is true when DOCKER_HOST points into graph-go's own
	// network namespace: a unix socket, a named pipe or a loopback TCP
	// address. That's a dind box, but also a socket mounted from the host
	// into a container detection failed to identify, so container IPs are
	// checked against LocalAddrs rather than assumed routable.
	DaemonLocal bool
	// LocalAddrs are graph-go's own IPv4 interface addresses, read when
	// Foreign and DaemonLocal and refreshed on every pass (a dind daemon
	// creates bridges after graph-go starts).
	LocalAddrs []netip.Addr
}

// onForeignDaemon reports whether graph-go runs in a container that isn't on
// the daemon it talks to.
func (s selfContext) onForeignDaemon() bool {
	return s.InContainer && s.Foreign
}

// address is where graph-go connects to reach a container's service.
type address struct {
	Host string
	Port uint16
	// Via says how the address was chosen, for logs and tests.
	Via string
}

const (
	viaPinnedNetwork = "pinned-network"
	viaSharedNetwork = "shared-network"
	viaPublishedPort = "published-port"
	viaContainerIP   = "container-ip"
	viaServiceName   = "service-name"
	viaFallback      = "fallback"
)

// resolveAddress picks the host:port graph-go uses to reach a container's
// service port, depending on where graph-go runs:
//
//  1. the docker.network from config, if the container is on it;
//  2. in a container: the container's IP on a network both share;
//  3. a published host port: on the host via its loopback (or the bound IP),
//     from a container via the gateway, when the port is bound on all
//     interfaces;
//  4. on a Linux host: the container IP, since bridge networks are routable
//     from the host there (not on Docker Desktop);
//  5. otherwise the Compose service name, which resolves only from inside
//     the project's network.
//
// When graph-go is in a container the daemon doesn't know (onForeignDaemon),
// steps 2-4 are replaced by foreignAddress.
//
// The Compose service name used to come first, which only worked when
// graph-go ran inside the same Compose project. A shared network's IP also
// avoids ambiguous DNS when two projects on one network both have a "db".
func resolveAddress(inspect container.InspectResponse, port uint16, pinned string, self selfContext, goos string) address {
	nets := containerNetworks(inspect)

	if pinned != "" {
		if ip, ok := nets[pinned]; ok {
			return address{Host: ip.String(), Port: port, Via: viaPinnedNetwork}
		}
	}

	if self.onForeignDaemon() {
		if a, ok := foreignAddress(inspect, port, self); ok {
			return a
		}
		return lastResortAddress(inspect, nets, port)
	}

	if self.InContainer {
		for _, name := range sortedKeys(nets) {
			if _, shared := self.Networks[name]; shared {
				return address{Host: nets[name].String(), Port: port, Via: viaSharedNetwork}
			}
		}
	}

	if a, ok := publishedAddress(inspect, port, self); ok {
		return a
	}

	if !self.InContainer && goos == "linux" {
		if ip, ok := firstNetworkIP(nets); ok {
			return address{Host: ip.String(), Port: port, Via: viaContainerIP}
		}
	}

	return lastResortAddress(inspect, nets, port)
}

// lastResortAddress is the Compose service name, else the container's first
// IP, else localhost.
func lastResortAddress(inspect container.InspectResponse, nets map[string]netip.Addr, port uint16) address {
	if inspect.Config != nil {
		if svc := inspect.Config.Labels[labelComposeService]; svc != "" {
			return address{Host: svc, Port: port, Via: viaServiceName}
		}
	}
	if ip, ok := firstNetworkIP(nets); ok {
		return address{Host: ip.String(), Port: port, Via: viaFallback}
	}
	return address{Host: "localhost", Port: port, Via: viaFallback}
}

// foreignAddress resolves a container for graph-go running in a container
// the daemon doesn't know. It only returns an address it can show is
// reachable; otherwise resolveAddress falls back to the service name as
// before, rather than dialing a guess with the target's credentials.
//
// With a local daemon: the container IP on a network whose subnet holds one
// of graph-go's own addresses. In a dind box that's every bridge, since they
// live in graph-go's network namespace; with a socket mounted into a
// container that couldn't be identified, only the networks it shares with
// the target (other bridges are isolated, and 127.0.0.1 is graph-go's own
// loopback, not the daemon host's).
//
// With a remote daemon: a published port on the daemon's host. Its container
// IPs aren't routable from here.
func foreignAddress(inspect container.InspectResponse, port uint16, self selfContext) (address, bool) {
	if self.DaemonLocal {
		if ip, ok := reachableNetworkIP(inspect, self.LocalAddrs); ok {
			return address{Host: ip.String(), Port: port, Via: viaContainerIP}, true
		}
		return address{}, false
	}
	return daemonPublishedAddress(inspect, port, self)
}

// daemonPublishedAddress finds a host binding for port/tcp reachable on a
// remote daemon's host: one bound everywhere via DaemonHost (when known), one
// bound to a specific IPv4 via that IP. Loopback bindings aren't reachable.
func daemonPublishedAddress(inspect container.InspectResponse, port uint16, self selfContext) (address, bool) {
	for _, b := range hostBindings(inspect, port) {
		switch {
		case !b.ip.IsValid() || b.ip.IsUnspecified():
			if self.DaemonHost != "" {
				return address{Host: self.DaemonHost, Port: b.port, Via: viaPublishedPort}, true
			}
		case !b.ip.IsLoopback():
			return address{Host: b.ip.String(), Port: b.port, Via: viaPublishedPort}, true
		}
	}
	return address{}, false
}

// reachableNetworkIP is the container's IPv4 address on the first network
// (by name) whose subnet holds one of local.
func reachableNetworkIP(inspect container.InspectResponse, local []netip.Addr) (netip.Addr, bool) {
	if inspect.NetworkSettings == nil {
		return netip.Addr{}, false
	}
	eps := inspect.NetworkSettings.Networks
	for _, name := range sortedKeys(eps) {
		ep := eps[name]
		if ep == nil || !ep.IPAddress.Is4() || ep.IPPrefixLen <= 0 {
			continue
		}
		subnet, err := ep.IPAddress.Prefix(ep.IPPrefixLen)
		if err != nil {
			continue
		}
		for _, a := range local {
			if subnet.Contains(a) {
				return ep.IPAddress, true
			}
		}
	}
	return netip.Addr{}, false
}

// firstNetworkIP is the container's IP on its first network by name, so the
// choice doesn't depend on map order.
func firstNetworkIP(nets map[string]netip.Addr) (netip.Addr, bool) {
	keys := sortedKeys(nets)
	if len(keys) == 0 {
		return netip.Addr{}, false
	}
	return nets[keys[0]], true
}

// publishedAddress finds a host binding for port/tcp that graph-go can reach.
func publishedAddress(inspect container.InspectResponse, port uint16, self selfContext) (address, bool) {
	for _, b := range hostBindings(inspect, port) {
		wildcard := !b.ip.IsValid() || b.ip.IsUnspecified()
		switch {
		case !self.InContainer && wildcard:
			return address{Host: "127.0.0.1", Port: b.port, Via: viaPublishedPort}, true
		case !self.InContainer:
			return address{Host: b.ip.String(), Port: b.port, Via: viaPublishedPort}, true
		case wildcard:
			// A port bound to the host's loopback isn't reachable from a
			// container; one bound everywhere is, through the gateway.
			if gw, ok := selfGateway(self); ok {
				return address{Host: gw.String(), Port: b.port, Via: viaPublishedPort}, true
			}
		}
	}
	return address{}, false
}

// hostBinding is a usable host binding of a container port: an IPv4 address
// (invalid or unspecified when bound everywhere) and a non-zero host port.
type hostBinding struct {
	ip   netip.Addr
	port uint16
}

// hostBindings lists the host bindings of port/tcp, in Docker's order. Only
// IPv4 bindings are kept: the address ends up inside DSNs and URLs built
// with plain host:port formatting. An IPv6 binding (including the "::"
// wildcard) may have no IPv4 listener behind it, so it must not be mapped
// to an IPv4 address; skipping it lets an IPv4 binding or the fallbacks win.
func hostBindings(inspect container.InspectResponse, port uint16) []hostBinding {
	if inspect.NetworkSettings == nil {
		return nil
	}
	p, ok := network.PortFrom(port, network.TCP)
	if !ok {
		return nil
	}
	var out []hostBinding
	for _, b := range inspect.NetworkSettings.Ports[p] {
		hostPort, err := strconv.ParseUint(b.HostPort, 10, 16)
		if err != nil || hostPort == 0 {
			continue
		}
		ip := b.HostIP
		if ip.IsValid() {
			if !ip.Unmap().Is4() {
				continue
			}
			ip = ip.Unmap()
		}
		out = append(out, hostBinding{ip: ip, port: uint16(hostPort)})
	}
	return out
}

// containerNetworks maps the container's networks to its IPv4 address on each.
func containerNetworks(inspect container.InspectResponse) map[string]netip.Addr {
	out := map[string]netip.Addr{}
	if inspect.NetworkSettings == nil {
		return out
	}
	for name, ep := range inspect.NetworkSettings.Networks {
		if ep != nil && ep.IPAddress.Is4() {
			out[name] = ep.IPAddress
		}
	}
	return out
}

// selfGateway is the gateway of the first (by name) network graph-go's
// container is on.
func selfGateway(self selfContext) (netip.Addr, bool) {
	for _, name := range sortedKeys(self.Networks) {
		if gw := self.Networks[name]; gw.Is4() {
			return gw, true
		}
	}
	return netip.Addr{}, false
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// detectSelf works out whether graph-go runs in a container and, if so,
// which one and on which networks. Failing to find the container on the
// daemon is not an error. If DOCKER_HOST points at a container on the daemon
// (a socket proxy in the same Compose project), graph-go shares that
// container's network; otherwise it's treated as on another daemon
// (onForeignDaemon) and reaches containers through the daemon's host.
func detectSelf(ctx context.Context, cli *client.Client, logger *zap.SugaredLogger) selfContext {
	if !inContainer() {
		return selfContext{}
	}
	self := selfContext{InContainer: true}

	var candidates []string
	if id := containerIDFromMountinfo(); id != "" {
		candidates = append(candidates, id)
	}
	// Docker sets the hostname to the short container ID unless --hostname
	// overrides it.
	if h, err := os.Hostname(); err == nil && h != "" {
		candidates = append(candidates, h)
	}

	for _, id := range candidates {
		res, err := cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
		if err != nil {
			logger.Debugw("docker: own container not found under this ID", "id", truncateID(id), "err", err)
			continue
		}
		self.ContainerID = res.Container.ID
		self.Networks = selfNetworks(res.Container)
		return self
	}

	host, local := daemonLocation(cli.DaemonHost())
	if !local && host != "" {
		if _, err := netip.ParseAddr(host); err != nil {
			self.RemoteHost = host
			classified, err := classifyRemote(ctx, cli, self)
			if err != nil {
				// Unknown: keep the in-container defaults (service names)
				// rather than mistake a same-daemon proxy for a remote
				// daemon; later passes ask again.
				logger.Warnw("docker: couldn't tell whether DOCKER_HOST is a container on this daemon, using service names for now", "host", host, "err", err)
				return self
			}
			if !classified.Foreign {
				logger.Debugw("docker: DOCKER_HOST is a container on this daemon, sharing its networks", "host", host, "networks", sortedKeys(classified.Networks))
			}
			return classified
		}
	}
	self.Foreign = true
	self.DaemonHost, self.DaemonLocal = host, local
	if local {
		addrs, err := interfaceAddrs()
		if err != nil {
			logger.Debugw("docker: failed to read own interface addresses", "err", err)
		}
		self.LocalAddrs = addrs
	}
	return self
}

// daemonContainerNetworks finds the container DOCKER_HOST's host name points
// at, when it runs on the daemon itself, and returns the networks graph-go
// reaches it on, mapped onto their gateways. Both the name and the resolved
// IP must match an endpoint: an IP alone could belong to a container inside
// a remote dind whose subnet overlaps graph-go's. So an IP-literal
// DOCKER_HOST pointing at a same-daemon proxy isn't recognised.
//
// No networks and a nil error means the host isn't such a container. An
// error means the daemon couldn't be asked, so the answer is unknown.
func daemonContainerNetworks(ctx context.Context, cli *client.Client, host string) (map[string]netip.Addr, error) {
	if host == "" {
		return nil, nil
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return nil, nil
	}
	// Ping already reached this host, but through an HTTP proxy its name
	// may not resolve here: don't let the resolver's retries stall startup.
	// A name that doesn't exist here can't be a container graph-go shares
	// a network with (Docker's DNS would answer for it); a timeout or
	// resolver failure says nothing, so the answer is unknown.
	dnsCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	ips, err := net.DefaultResolver.LookupNetIP(dnsCtx, "ip4", host)
	cancel()
	if err != nil {
		var dnsErr *net.DNSError
		if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
			return nil, nil
		}
		return nil, fmt.Errorf("resolve %s: %w", host, err)
	}
	if len(ips) == 0 {
		return nil, nil
	}
	apiCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	res, err := cli.ContainerList(apiCtx, client.ContainerListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	// The list leaves network aliases out; only inspect has them.
	var inspectErr error
	aliases := func(id, network string) []string {
		res, err := cli.ContainerInspect(apiCtx, id, client.ContainerInspectOptions{})
		if errdefs.IsNotFound(err) {
			return nil // removed since the list
		}
		if err != nil {
			inspectErr = fmt.Errorf("inspect %s: %w", truncateID(id), err)
			return nil
		}
		if res.Container.NetworkSettings == nil {
			return nil
		}
		ep := res.Container.NetworkSettings.Networks[network]
		if ep == nil {
			return nil
		}
		return append(slices.Clone(ep.Aliases), ep.DNSNames...)
	}
	nets := matchDaemonContainer(res.Items, host, ips, aliases)
	if len(nets) == 0 && inspectErr != nil {
		return nil, inspectErr
	}
	return nets, nil
}

// matchDaemonContainer returns the networks, mapped onto their gateways, on
// which a running container has one of ips and is known as host: by its
// Compose service, its name, or one of the endpoint's aliases (looked up
// only for endpoints whose IP matches). Names compare like DNS: case
// doesn't matter and a trailing dot is ignored.
func matchDaemonContainer(items []container.Summary, host string, ips []netip.Addr, aliases func(id, network string) []string) map[string]netip.Addr {
	host = strings.TrimSuffix(host, ".")
	isHost := func(names []string) bool {
		return slices.ContainsFunc(names, func(n string) bool { return strings.EqualFold(n, host) })
	}
	nets := map[string]netip.Addr{}
	for _, ctr := range items {
		if ctr.NetworkSettings == nil {
			continue
		}
		names := []string{ctr.Labels[labelComposeService]}
		for _, n := range ctr.Names {
			names = append(names, strings.TrimPrefix(n, "/"))
		}
		for name, ep := range ctr.NetworkSettings.Networks {
			if ep == nil || !slices.Contains(ips, ep.IPAddress.Unmap()) {
				continue
			}
			if isHost(names) || isHost(aliases(ctr.ID, name)) {
				nets[name] = ep.Gateway
			}
		}
	}
	return nets
}

// interfaceAddrs lists graph-go's own non-loopback IPv4 addresses.
func interfaceAddrs() ([]netip.Addr, error) {
	ifaddrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	var out []netip.Addr
	for _, a := range ifaddrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		ip, ok := netip.AddrFromSlice(ipnet.IP)
		if !ok {
			continue
		}
		if ip = ip.Unmap(); ip.Is4() && !ip.IsLoopback() {
			out = append(out, ip)
		}
	}
	return out, nil
}

// daemonLocation turns a DOCKER_HOST-style daemon address into the host its
// published ports are reached at, and whether the daemon shares graph-go's
// network namespace. A unix socket or named pipe is local, as is a loopback
// or unspecified TCP address. A non-loopback IPv6 literal yields no host,
// since addresses are formatted as plain host:port.
func daemonLocation(daemonHost string) (host string, local bool) {
	u, err := url.Parse(daemonHost)
	if err != nil {
		return "", false
	}
	switch u.Scheme {
	case "unix", "npipe":
		return "127.0.0.1", true
	}
	h := u.Hostname()
	if h == "" {
		return "", false
	}
	if strings.EqualFold(h, "localhost") {
		return "127.0.0.1", true
	}
	ip, err := netip.ParseAddr(h)
	if err != nil {
		return h, false
	}
	ip = ip.Unmap()
	switch {
	case ip.IsLoopback() || ip.IsUnspecified():
		return "127.0.0.1", true
	case ip.Is4():
		return ip.String(), false
	default:
		return "", false
	}
}

// classifyRemote decides, for an unidentified self whose DOCKER_HOST is the
// host name self.RemoteHost, whether that names a container on the daemon
// (graph-go then shares its networks) or the daemon is foreign. On error
// self is returned unchanged.
func classifyRemote(ctx context.Context, cli *client.Client, self selfContext) (selfContext, error) {
	nets, err := daemonContainerNetworks(ctx, cli, self.RemoteHost)
	if err != nil {
		return self, err
	}
	out := selfContext{InContainer: true, RemoteHost: self.RemoteHost}
	if len(nets) > 0 {
		out.Networks = nets
		return out, nil
	}
	out.Foreign = true
	out.DaemonHost = self.RemoteHost
	return out, nil
}

// refreshSelf re-reads the networks graph-go's container is attached to, so
// a `docker network connect` after startup is picked up on the next
// discovery pass. With a host-name DOCKER_HOST and no own container it
// re-classifies the daemon (classifyRemote); on a foreign local daemon it re-reads graph-go's own
// addresses instead. On error the given self is returned unchanged.
func refreshSelf(ctx context.Context, cli *client.Client, self selfContext) (selfContext, error) {
	if self.onForeignDaemon() && self.DaemonLocal {
		addrs, err := interfaceAddrs()
		if err != nil {
			return self, err
		}
		self.LocalAddrs = addrs
		return self, nil
	}
	if self.RemoteHost != "" {
		return classifyRemote(ctx, cli, self)
	}
	if self.ContainerID == "" {
		return self, nil
	}
	res, err := cli.ContainerInspect(ctx, self.ContainerID, client.ContainerInspectOptions{})
	if err != nil {
		return self, err
	}
	self.Networks = selfNetworks(res.Container)
	return self, nil
}

// selfNetworks maps each network of graph-go's container onto its gateway.
func selfNetworks(inspect container.InspectResponse) map[string]netip.Addr {
	nets := map[string]netip.Addr{}
	if ns := inspect.NetworkSettings; ns != nil {
		for name, ep := range ns.Networks {
			if ep != nil {
				nets[name] = ep.Gateway
			}
		}
	}
	return nets
}

// inContainer reports whether the process runs in a Docker or Podman
// container.
func inContainer() bool {
	for _, marker := range []string{"/.dockerenv", "/run/.containerenv"} {
		if _, err := os.Stat(marker); err == nil {
			return true
		}
	}
	return false
}

var mountinfoContainerID = regexp.MustCompile(`/containers/([0-9a-f]{64})/`)

// containerIDFromMountinfo reads graph-go's container ID from the bind
// mounts Docker sets up (/etc/hostname and friends live under
// /var/lib/docker/containers/<id>/). Works on cgroup v2, where
// /proc/self/cgroup no longer carries the ID.
func containerIDFromMountinfo() string {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return ""
	}
	defer f.Close()
	return parseMountinfoContainerID(f)
}

func parseMountinfoContainerID(r io.Reader) string {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		if m := mountinfoContainerID.FindStringSubmatch(sc.Text()); m != nil {
			return m[1]
		}
	}
	return ""
}
