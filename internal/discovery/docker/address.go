package docker

import (
	"bufio"
	"context"
	"io"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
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
	// DaemonHost and DaemonLocal say where the Docker daemon runs, for when
	// graph-go is in a container the daemon doesn't know (see
	// onForeignDaemon). DaemonHost is where its published ports are
	// reached: DOCKER_HOST's host, or 127.0.0.1 when DaemonLocal. Empty
	// when no IPv4 host can be used.
	DaemonHost string
	// DaemonLocal is true when the daemon shares graph-go's network
	// namespace: a unix socket, a named pipe or a loopback TCP address.
	DaemonLocal bool
}

// onForeignDaemon reports whether graph-go runs in a container that isn't on
// the daemon it talks to, e.g. a docker:dind box or a CI job reaching a dind
// service over DOCKER_HOST. Gateways and shared networks don't apply then.
func (s selfContext) onForeignDaemon() bool {
	return s.InContainer && s.ContainerID == ""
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
		if a, ok := foreignAddress(inspect, nets, port, self); ok {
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
// the daemon doesn't know. With a local daemon (a dind box) its bridge
// networks live in graph-go's network namespace, so the container IP is
// routable and comes first; it also works for a self that just couldn't be
// identified but shares the target's network. With a remote daemon the
// container IPs aren't routable, so a published port on the daemon host
// comes first.
func foreignAddress(inspect container.InspectResponse, nets map[string]netip.Addr, port uint16, self selfContext) (address, bool) {
	ip, hasIP := firstNetworkIP(nets)
	if self.DaemonLocal && hasIP {
		return address{Host: ip.String(), Port: port, Via: viaContainerIP}, true
	}
	if a, ok := daemonPublishedAddress(inspect, port, self); ok {
		return a, true
	}
	if hasIP {
		return address{Host: ip.String(), Port: port, Via: viaContainerIP}, true
	}
	return address{}, false
}

// daemonPublishedAddress finds a host binding for port/tcp reachable on the
// daemon's host: one bound everywhere via DaemonHost, one bound to a
// specific IPv4 via that IP. A loopback binding is only reachable when the
// daemon is local.
func daemonPublishedAddress(inspect container.InspectResponse, port uint16, self selfContext) (address, bool) {
	if self.DaemonHost == "" {
		return address{}, false
	}
	for _, b := range hostBindings(inspect, port) {
		hostPort := b.port
		switch {
		case !b.ip.IsValid() || b.ip.IsUnspecified():
			return address{Host: self.DaemonHost, Port: hostPort, Via: viaPublishedPort}, true
		case b.ip.IsLoopback():
			if self.DaemonLocal {
				return address{Host: "127.0.0.1", Port: hostPort, Via: viaPublishedPort}, true
			}
		default:
			return address{Host: b.ip.String(), Port: hostPort, Via: viaPublishedPort}, true
		}
	}
	return address{}, false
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
// daemon is not an error: graph-go is then treated as on another daemon
// (onForeignDaemon) and reaches containers through the daemon's host.
func detectSelf(ctx context.Context, cli *client.Client) selfContext {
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
			continue
		}
		self.ContainerID = res.Container.ID
		self.Networks = selfNetworks(res.Container)
		break
	}
	if self.ContainerID == "" {
		self.DaemonHost, self.DaemonLocal = daemonLocation(cli.DaemonHost())
	}
	return self
}

// daemonLocation turns a DOCKER_HOST-style daemon address into the host its
// published ports are reached at, and whether the daemon shares graph-go's
// network namespace. A unix socket or named pipe is local, as is a loopback
// TCP address. A non-loopback IPv6 literal yields no host, since addresses
// are formatted as plain host:port.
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
	if h == "localhost" {
		return "127.0.0.1", true
	}
	ip, err := netip.ParseAddr(h)
	if err != nil {
		return h, false
	}
	ip = ip.Unmap()
	switch {
	case ip.IsLoopback():
		return "127.0.0.1", true
	case ip.Is4():
		return ip.String(), false
	default:
		return "", false
	}
}

// refreshSelf re-reads the networks graph-go's container is attached to, so
// a `docker network connect` after startup is picked up on the next
// discovery pass. On error the given networks are returned unchanged.
func refreshSelf(ctx context.Context, cli *client.Client, self selfContext) (selfContext, error) {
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
