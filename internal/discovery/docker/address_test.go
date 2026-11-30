package docker

import (
	"fmt"
	"net/netip"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/stretchr/testify/assert"
)

type binding struct {
	ip   string
	port string
}

// target builds the inspect data resolveAddress reads: Compose service label,
// networks with IPs, and the host bindings of 5432/tcp.
func target(service string, nets map[string]string, published ...binding) container.InspectResponse {
	eps := map[string]*network.EndpointSettings{}
	for name, ip := range nets {
		eps[name] = &network.EndpointSettings{IPAddress: netip.MustParseAddr(ip), IPPrefixLen: 16}
	}
	var bindings []network.PortBinding
	for _, b := range published {
		pb := network.PortBinding{HostPort: b.port}
		if b.ip != "" {
			pb.HostIP = netip.MustParseAddr(b.ip)
		}
		bindings = append(bindings, pb)
	}
	ports := network.PortMap{}
	if len(bindings) > 0 {
		ports[network.MustParsePort("5432/tcp")] = bindings
	}
	labels := map[string]string{}
	if service != "" {
		labels[labelComposeService] = service
	}
	return container.InspectResponse{
		Config:          &container.Config{Labels: labels},
		NetworkSettings: &container.NetworkSettings{Networks: eps, Ports: ports},
	}
}

func TestResolveAddress(t *testing.T) {
	host := selfContext{}
	// A dind box: the daemon's bridges are interfaces of graph-go's own.
	dind := selfContext{InContainer: true, Foreign: true, DaemonHost: "127.0.0.1", DaemonLocal: true,
		LocalAddrs: []netip.Addr{netip.MustParseAddr("172.20.0.1"), netip.MustParseAddr("172.21.0.1")}}
	// The host socket mounted into a container that wasn't identified,
	// attached to trader_default only.
	mounted := selfContext{InContainer: true, Foreign: true, DaemonHost: "127.0.0.1", DaemonLocal: true,
		LocalAddrs: []netip.Addr{netip.MustParseAddr("172.20.0.9")}}
	ciJob := selfContext{InContainer: true, Foreign: true, DaemonHost: "docker"}
	inNet := func(nets ...string) selfContext {
		s := selfContext{InContainer: true, ContainerID: "self", Networks: map[string]netip.Addr{}}
		for i, n := range nets {
			s.Networks[n] = netip.MustParseAddr(fmt.Sprintf("172.30.%d.1", i))
		}
		return s
	}

	tests := []struct {
		name   string
		in     container.InspectResponse
		pinned string
		self   selfContext
		goos   string
		want   address
	}{
		{
			// The bug: on the host the Compose service name doesn't resolve.
			name: "host, linux, unpublished: container IP, not the service name",
			in:   target("db", map[string]string{"trader_default": "172.20.0.3"}),
			self: host, goos: "linux",
			want: address{Host: "172.20.0.3", Port: 5432, Via: viaContainerIP},
		},
		{
			name: "host, published on all interfaces: loopback and the host port",
			in:   target("db", map[string]string{"trader_default": "172.20.0.3"}, binding{"0.0.0.0", "55432"}),
			self: host, goos: "linux",
			want: address{Host: "127.0.0.1", Port: 55432, Via: viaPublishedPort},
		},
		{
			name: "host, published on a specific IPv4: that IP",
			in:   target("db", map[string]string{"trader_default": "172.20.0.3"}, binding{"127.0.0.1", "55432"}),
			self: host, goos: "darwin",
			want: address{Host: "127.0.0.1", Port: 55432, Via: viaPublishedPort},
		},
		{
			name: "host, published on IPv6 loopback only: binding skipped",
			in:   target("db", map[string]string{"trader_default": "172.20.0.3"}, binding{"::1", "55432"}),
			self: host, goos: "linux",
			want: address{Host: "172.20.0.3", Port: 5432, Via: viaContainerIP},
		},
		{
			name: "host, published on the IPv6 wildcard only: binding skipped",
			in:   target("db", map[string]string{"trader_default": "172.20.0.3"}, binding{"::", "55432"}),
			self: host, goos: "linux",
			want: address{Host: "172.20.0.3", Port: 5432, Via: viaContainerIP},
		},
		{
			name: "host, published on both wildcards, IPv6 listed first: the IPv4 binding",
			in:   target("db", map[string]string{"trader_default": "172.20.0.3"}, binding{"::", "55433"}, binding{"0.0.0.0", "55432"}),
			self: host, goos: "linux",
			want: address{Host: "127.0.0.1", Port: 55432, Via: viaPublishedPort},
		},
		{
			name: "in container, published on the IPv6 wildcard only: not via the gateway",
			in:   target("db", map[string]string{"trader_default": "172.20.0.3"}, binding{"::", "55432"}),
			self: inNet("bridge"), goos: "linux",
			want: address{Host: "db", Port: 5432, Via: viaServiceName},
		},
		{
			// Docker Desktop: bridge IPs aren't routable from macOS.
			name: "host, darwin, unpublished: service name as the last resort",
			in:   target("db", map[string]string{"trader_default": "172.20.0.3"}),
			self: host, goos: "darwin",
			want: address{Host: "db", Port: 5432, Via: viaServiceName},
		},
		{
			name: "in container, shared network: IP on it",
			in:   target("db", map[string]string{"trader_default": "172.20.0.3", "other": "172.21.0.3"}),
			self: inNet("trader_default"), goos: "linux",
			want: address{Host: "172.20.0.3", Port: 5432, Via: viaSharedNetwork},
		},
		{
			// The README docker run: graph-go on the default bridge.
			name: "in container, no shared network, published everywhere: via the gateway",
			in:   target("db", map[string]string{"trader_default": "172.20.0.3"}, binding{"0.0.0.0", "55432"}),
			self: inNet("bridge"), goos: "linux",
			want: address{Host: "172.30.0.1", Port: 55432, Via: viaPublishedPort},
		},
		{
			name: "in container, published on host loopback only: unreachable, service name",
			in:   target("db", map[string]string{"trader_default": "172.20.0.3"}, binding{"127.0.0.1", "55432"}),
			self: inNet("bridge"), goos: "linux",
			want: address{Host: "db", Port: 5432, Via: viaServiceName},
		},
		{
			// #69: a docker:dind box, the daemon runs next to graph-go.
			name: "foreign local daemon, published: container IP, routable from here",
			in:   target("db", map[string]string{"trader_default": "172.20.0.3"}, binding{"0.0.0.0", "55432"}),
			self: dind, goos: "linux",
			want: address{Host: "172.20.0.3", Port: 5432, Via: viaContainerIP},
		},
		{
			name: "foreign local daemon, no networks, published on loopback: service name, 127.0.0.1 is our own",
			in:   target("db", nil, binding{"127.0.0.1", "55432"}),
			self: dind, goos: "linux",
			want: address{Host: "db", Port: 5432, Via: viaServiceName},
		},
		{
			// #69: a CI job reaching a dind service over DOCKER_HOST.
			name: "foreign remote daemon, published everywhere: daemon host",
			in:   target("db", map[string]string{"trader_default": "172.20.0.3"}, binding{"0.0.0.0", "32768"}),
			self: ciJob, goos: "linux",
			want: address{Host: "docker", Port: 32768, Via: viaPublishedPort},
		},
		{
			name: "foreign remote daemon, published on a specific IPv4: that IP",
			in:   target("db", map[string]string{"trader_default": "172.20.0.3"}, binding{"10.0.0.5", "32768"}),
			self: ciJob, goos: "linux",
			want: address{Host: "10.0.0.5", Port: 32768, Via: viaPublishedPort},
		},
		{
			name: "foreign remote daemon, published on its loopback only: unreachable, service name",
			in:   target("db", map[string]string{"trader_default": "172.20.0.3"}, binding{"127.0.0.1", "32768"}),
			self: ciJob, goos: "linux",
			want: address{Host: "db", Port: 5432, Via: viaServiceName},
		},
		{
			name: "foreign remote daemon, published on IPv6 only: service name",
			in:   target("db", map[string]string{"trader_default": "172.20.0.3"}, binding{"::", "32768"}),
			self: ciJob, goos: "linux",
			want: address{Host: "db", Port: 5432, Via: viaServiceName},
		},
		{
			// Review of #70: the alphabetically first network is isolated
			// from graph-go; the shared one is picked by subnet.
			name: "foreign local daemon, mounted socket: IP on the network graph-go is on",
			in:   target("db", map[string]string{"a_backend": "172.22.0.3", "trader_default": "172.20.0.3"}),
			self: mounted, goos: "linux",
			want: address{Host: "172.20.0.3", Port: 5432, Via: viaContainerIP},
		},
		{
			name: "foreign local daemon, no subnet of ours, published everywhere: service name, not our loopback",
			in:   target("db", map[string]string{"a_backend": "172.22.0.3"}, binding{"0.0.0.0", "55432"}),
			self: mounted, goos: "linux",
			want: address{Host: "db", Port: 5432, Via: viaServiceName},
		},
		{
			name: "foreign local daemon, no subnet of ours, unpublished: service name",
			in:   target("db", map[string]string{"a_backend": "172.22.0.3"}),
			self: mounted, goos: "linux",
			want: address{Host: "db", Port: 5432, Via: viaServiceName},
		},
		{
			name: "foreign remote daemon, loopback binding listed first: the wildcard one",
			in:   target("db", map[string]string{"trader_default": "172.20.0.3"}, binding{"127.0.0.1", "32769"}, binding{"0.0.0.0", "32768"}),
			self: ciJob, goos: "linux",
			want: address{Host: "docker", Port: 32768, Via: viaPublishedPort},
		},
		{
			// Review of #70: DOCKER_HOST is a socket proxy on this daemon, so
			// detectSelf gives graph-go the proxy's network, not Foreign.
			name: "in container via a proxy on this daemon: shared network as usual",
			in:   target("db", map[string]string{"graph-go_default": "172.25.0.4"}, binding{"0.0.0.0", "55432"}),
			self: selfContext{InContainer: true, Networks: map[string]netip.Addr{"graph-go_default": netip.MustParseAddr("172.25.0.1")}}, goos: "linux",
			want: address{Host: "172.25.0.4", Port: 5432, Via: viaSharedNetwork},
		},
		{
			name: "host, published on an IPv4-mapped address: unmapped",
			in:   target("db", map[string]string{"trader_default": "172.20.0.3"}, binding{"::ffff:10.0.0.5", "55432"}),
			self: host, goos: "linux",
			want: address{Host: "10.0.0.5", Port: 55432, Via: viaPublishedPort},
		},
		{
			name: "in container, published on the IPv4-mapped wildcard: via the gateway",
			in:   target("db", map[string]string{"trader_default": "172.20.0.3"}, binding{"::ffff:0.0.0.0", "55432"}),
			self: inNet("bridge"), goos: "linux",
			want: address{Host: "172.30.0.1", Port: 55432, Via: viaPublishedPort},
		},
		{
			// IPv6 DOCKER_HOST: no host for wildcard bindings, but a
			// specific IPv4 binding names its own destination.
			name: "foreign daemon, no usable host, published on a specific IPv4: that IP",
			in:   target("db", map[string]string{"trader_default": "172.20.0.3"}, binding{"0.0.0.0", "32769"}, binding{"10.0.0.5", "32768"}),
			self: selfContext{InContainer: true, Foreign: true}, goos: "linux",
			want: address{Host: "10.0.0.5", Port: 32768, Via: viaPublishedPort},
		},
		{
			name: "foreign daemon, no usable host: service name, container IPs are unroutable",
			in:   target("db", map[string]string{"trader_default": "172.20.0.3"}, binding{"0.0.0.0", "32768"}),
			self: selfContext{InContainer: true, Foreign: true}, goos: "linux",
			want: address{Host: "db", Port: 5432, Via: viaServiceName},
		},
		{
			name: "foreign daemon, nothing published, no networks: service name",
			in:   target("db", nil),
			self: ciJob, goos: "linux",
			want: address{Host: "db", Port: 5432, Via: viaServiceName},
		},
		{
			name:   "foreign daemon, pinned network still wins",
			in:     target("db", map[string]string{"trader_default": "172.20.0.3", "infra": "10.9.0.4"}, binding{"0.0.0.0", "32768"}),
			pinned: "infra", self: ciJob, goos: "linux",
			want: address{Host: "10.9.0.4", Port: 5432, Via: viaPinnedNetwork},
		},
		{
			name:   "pinned network wins",
			in:     target("db", map[string]string{"trader_default": "172.20.0.3", "infra": "10.9.0.4"}, binding{"0.0.0.0", "55432"}),
			pinned: "infra", self: host, goos: "linux",
			want: address{Host: "10.9.0.4", Port: 5432, Via: viaPinnedNetwork},
		},
		{
			name: "plain container, no networks: localhost",
			in:   container.InspectResponse{},
			self: host, goos: "linux",
			want: address{Host: "localhost", Port: 5432, Via: viaFallback},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, resolveAddress(tt.in, 5432, tt.pinned, tt.self, tt.goos))
		})
	}
}

func TestResolveAddress_MultipleNetworksIsDeterministic(t *testing.T) {
	in := target("", map[string]string{"zeta": "172.22.0.2", "alpha": "172.21.0.2", "mid": "172.23.0.2"})
	for range 20 {
		assert.Equal(t, "172.21.0.2", resolveAddress(in, 5432, "", selfContext{}, "linux").Host)
	}
}

func TestDaemonLocation(t *testing.T) {
	tests := []struct {
		daemon    string
		wantHost  string
		wantLocal bool
	}{
		{"unix:///var/run/docker.sock", "127.0.0.1", true},
		{"npipe:////./pipe/docker_engine", "127.0.0.1", true},
		{"tcp://docker:2375", "docker", false},
		{"tcp://10.0.0.5:2376", "10.0.0.5", false},
		{"tcp://127.0.0.1:2375", "127.0.0.1", true},
		{"tcp://localhost:2375", "127.0.0.1", true},
		{"tcp://[::1]:2375", "127.0.0.1", true},
		{"tcp://[::ffff:10.0.0.5]:2375", "10.0.0.5", false},
		{"tcp://[fd00::5]:2375", "", false},
		{"tcp://LOCALHOST:2375", "127.0.0.1", true},
		{"tcp://0.0.0.0:2375", "127.0.0.1", true},
		{"https://build-host:2376", "build-host", false},
		{"::not a url", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.daemon, func(t *testing.T) {
			host, local := daemonLocation(tt.daemon)
			assert.Equal(t, tt.wantHost, host)
			assert.Equal(t, tt.wantLocal, local)
		})
	}
}

func TestMatchDaemonContainer(t *testing.T) {
	proxyIP := netip.MustParseAddr("172.25.0.2")
	gw := netip.MustParseAddr("172.25.0.1")
	// What ContainerList returns: no aliases on the endpoint.
	ctr := func(id, name, service string, ip netip.Addr) container.Summary {
		return container.Summary{
			ID:     id,
			Names:  []string{"/" + name},
			Labels: map[string]string{labelComposeService: service},
			NetworkSettings: &container.NetworkSettingsSummary{Networks: map[string]*network.EndpointSettings{
				"app_default": {IPAddress: ip, Gateway: gw, IPPrefixLen: 16},
			}},
		}
	}
	// What ContainerInspect would add, keyed by container ID and network.
	inspected := map[string][]string{"sockproxy/app_default": {"docker-proxy", "sockproxy"}}
	var looked []string
	aliases := func(id, network string) []string {
		looked = append(looked, id+"/"+network)
		return inspected[id+"/"+network]
	}
	match := func(host string, items ...container.Summary) map[string]netip.Addr {
		return matchDaemonContainer(items, host, []netip.Addr{proxyIP}, aliases)
	}
	want := map[string]netip.Addr{"app_default": gw}

	assert.Equal(t, want, match("docker-proxy", ctr("c1", "app-docker-proxy-1", "docker-proxy", proxyIP)), "compose service")
	assert.Equal(t, want, match("proxy", ctr("c2", "proxy", "", proxyIP)), "container name")
	assert.Equal(t, want, match("Docker-Proxy.", ctr("c1", "app-docker-proxy-1", "docker-proxy", proxyIP)), "case and trailing dot")
	assert.Equal(t, want, match("docker-proxy", ctr("sockproxy", "sockproxy", "", proxyIP)), "network alias, from inspect")
	assert.Empty(t, match("docker", ctr("c3", "docker", "", netip.MustParseAddr("172.25.0.9"))), "name matches, IP doesn't")
	// A dind's inner container reusing the CI service's IP isn't a match.
	assert.Empty(t, match("docker", ctr("c4", "db", "db", proxyIP)), "IP matches, name doesn't")
	assert.Empty(t, match("docker", container.Summary{Names: []string{"/docker"}}), "no network settings")

	looked = nil
	match("docker-proxy", ctr("c5", "other", "", netip.MustParseAddr("172.25.0.9")), ctr("c1", "x", "docker-proxy", proxyIP))
	assert.Empty(t, looked, "inspect only for an IP match the list can't name")
}

func TestParseMountinfoContainerID(t *testing.T) {
	id := strings.Repeat("ab12", 16)
	mountinfo := strings.Join([]string{
		"812 790 0:47 / / rw,relatime master:1 - overlay overlay rw",
		"830 812 259:2 /var/lib/docker/containers/" + id + "/hostname /etc/hostname rw,relatime - ext4 /dev/nvme0n1p2 rw",
	}, "\n")

	assert.Equal(t, id, parseMountinfoContainerID(strings.NewReader(mountinfo)))
	assert.Empty(t, parseMountinfoContainerID(strings.NewReader("812 790 0:47 / / rw - overlay overlay rw")))
}

func TestServicePort(t *testing.T) {
	assert.Equal(t, uint16(5432), servicePort(TypePostgres, nil))
	assert.Equal(t, uint16(8080), servicePort(TypeHTTP, map[string]string{}))
	assert.Equal(t, uint16(3000), servicePort(TypeHTTP, map[string]string{"PORT": "3000"}))
	assert.Equal(t, uint16(8080), servicePort(TypeHTTP, map[string]string{"PORT": "nope"}))
}
