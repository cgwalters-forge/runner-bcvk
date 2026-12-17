package network

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/BurntSushi/toml"
)

// The rules act inside Podman's rootless network namespace, before pasta or
// slirp4netns translate addresses to the host. An option that maps a public
// address to the host would slip past them, so only these are accepted.
var harmlessOptions = map[string][]string{
	"pasta":       {"--ipv4-only", "-4", "--no-map-gw"},
	"slirp4netns": {"allow_host_loopback=false", "enable_ipv6=false"},
}

// systemConfDirs are where containers.conf and its drop-ins live, before the
// user's own configuration directory.
var systemConfDirs = []string{"/usr/share/containers", "/etc/containers"}

type podmanInfo struct {
	Host struct {
		NetworkBackend     string
		RootlessNetworkCmd string
		Security           struct{ Rootless bool }
	}
	Store struct{ RunRoot string }
}

// checkPodman refuses a Podman whose network setup the rules don't cover.
func checkPodman(ctx context.Context) (podmanInfo, error) {
	var info podmanInfo
	out, err := podman(ctx, "info", "--format", "json")
	if err != nil {
		return info, err
	}
	if err := json.Unmarshal(out, &info); err != nil {
		return info, fmt.Errorf("decoding podman info: %w", err)
	}
	cmd := info.Host.RootlessNetworkCmd
	if !info.Host.Security.Rootless || info.Host.NetworkBackend != "netavark" || harmlessOptions[cmd] == nil {
		return info, fmt.Errorf("expected rootless Podman with Netavark and pasta or slirp4netns, got backend %q and %q",
			info.Host.NetworkBackend, cmd)
	}
	files, err := containersConfFiles()
	if err != nil {
		return info, err
	}
	for _, file := range files {
		if err := checkConfFile(file); err != nil {
			return info, err
		}
	}
	return info, nil
}

// containersConfFiles lists every file that can set Podman's network
// options, whether or not the precedence rules let it win.
func containersConfFiles() ([]string, error) {
	user, err := os.UserConfigDir()
	if err != nil {
		return nil, err
	}
	files := []string{os.Getenv("CONTAINERS_CONF"), os.Getenv("CONTAINERS_CONF_OVERRIDE")}
	uid := strconv.Itoa(os.Getuid())
	for _, dir := range append(slices.Clone(systemConfDirs), filepath.Join(user, "containers")) {
		files = append(files, filepath.Join(dir, "containers.conf"))
		for _, pattern := range []string{"containers.conf.d/*.conf", "containers.rootless.conf.d/*.conf",
			"containers.rootless.conf.d/" + uid + "/*.conf"} {
			matches, err := filepath.Glob(filepath.Join(dir, pattern))
			if err != nil {
				return nil, err
			}
			files = append(files, matches...)
		}
	}
	return slices.DeleteFunc(files, func(f string) bool { return f == "" }), nil
}

func checkConfFile(path string) error {
	var conf struct {
		Network struct {
			DefaultRootlessNetworkCmd string `toml:"default_rootless_network_cmd"`
			PastaOptions              []any  `toml:"pasta_options"`
		}
		Engine struct {
			NetworkCmdOptions []any `toml:"network_cmd_options"`
		}
	}
	_, err := toml.DecodeFile(path, &conf)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading Podman configuration: %w", err)
	}
	if cmd := conf.Network.DefaultRootlessNetworkCmd; cmd != "" && harmlessOptions[cmd] == nil {
		return fmt.Errorf("%s: unsupported default_rootless_network_cmd %q", path, cmd)
	}
	for _, opts := range []struct {
		cmd    string
		values []any
	}{{"pasta", conf.Network.PastaOptions}, {"slirp4netns", conf.Engine.NetworkCmdOptions}} {
		for _, v := range opts.values {
			// containers.conf allows {append = true} among the values.
			if m, ok := v.(map[string]any); ok && len(m) == 1 && m["append"] != nil {
				continue
			}
			if s, ok := v.(string); !ok || !slices.Contains(harmlessOptions[opts.cmd], s) {
				return fmt.Errorf("%s: %s option %v is not known to be safe with the VM network rules", path, opts.cmd, v)
			}
		}
	}
	return nil
}

// hostAddresses lists this host's IPv4 addresses that prefixes don't cover:
// pasta and slirp4netns turn a connection to one into one from the host to
// itself. Ready reads them again before each boot.
func hostAddresses(prefixes []netip.Prefix) ([]netip.Prefix, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, fmt.Errorf("listing the host's addresses: %w", err)
	}
	var host []netip.Prefix
	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		if addr, ok := netip.AddrFromSlice(ipnet.IP); ok {
			if addr = addr.Unmap(); addr.Is4() && !isBlocked(addr, prefixes) {
				host = append(host, netip.PrefixFrom(addr, 32))
			}
		}
	}
	return host, nil
}

// pastaAddresses refuses the addresses Podman had pasta map to the host
// unless the rules block them, and returns the host's addresses that pasta
// copied into the namespace: traffic to those stays in the namespace, where
// other containers' published ports are. It needs the namespace up.
func pastaAddresses(info podmanInfo, prefixes []netip.Prefix) ([]netip.Prefix, error) {
	if info.Host.RootlessNetworkCmd != "pasta" {
		return nil, nil
	}
	path := filepath.Join(info.Store.RunRoot, "networks", "rootless-netns", "info.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading Podman's pasta settings: %w", err)
	}
	var netns struct{ IPAddresses, DnsForwardIps, MapGuestIps []netip.Addr }
	if err := json.Unmarshal(data, &netns); err != nil {
		return nil, fmt.Errorf("decoding %s: %w", path, err)
	}
	// The rules drop all IPv6.
	for _, addr := range append(netns.DnsForwardIps, netns.MapGuestIps...) {
		if addr.Unmap().Is4() && !isBlocked(addr, prefixes) {
			return nil, fmt.Errorf("pasta maps %s to the host, outside the blocked destinations", addr)
		}
	}
	var host []netip.Prefix
	for _, addr := range netns.IPAddresses {
		if addr = addr.Unmap(); addr.Is4() && !isBlocked(addr, prefixes) {
			host = append(host, netip.PrefixFrom(addr, 32))
		}
	}
	return host, nil
}
