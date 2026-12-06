package uplink

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"path"
	"slices"
	"sort"
	"strings"
)

// Link is one host interface that could carry a connection.
// Kind is one of ethernet, vlan, wifi, other. A zero Addr or Gateway means
// none is known.
type Link struct {
	Name    string
	Up      bool
	Kind    string
	VLANID  int
	Addr    netip.Addr
	Gateway netip.Addr
}

// skipPatterns are interfaces that never carry a connection: loopback and
// container engine plumbing.
var skipPatterns = []string{"lo", "podman*", "veth*", "docker*", "br-*", "cni*"}

type ipLink struct {
	IfName   string   `json:"ifname"`
	Flags    []string `json:"flags"`
	LinkType string   `json:"link_type"`
	LinkInfo *struct {
		InfoKind string `json:"info_kind"`
		InfoData struct {
			ID int `json:"id"`
		} `json:"info_data"`
	} `json:"linkinfo"`
}

type ipAddr struct {
	IfName   string `json:"ifname"`
	AddrInfo []struct {
		Family string `json:"family"`
		Local  string `json:"local"`
		Scope  string `json:"scope"`
	} `json:"addr_info"`
}

type ipRoute struct {
	Dst     string `json:"dst"`
	Gateway string `json:"gateway"`
	Dev     string `json:"dev"`
	Metric  int    `json:"metric"`
}

// Discover lists usable interfaces, sorted by name, from
// "ip -j -d link show", "ip -j -4 addr show" and "ip -j -4 route show
// default". Container plumbing and names that fail the interface-name check
// are skipped. A link is Up when it is administratively up and has carrier.
// Gateway is the IPv4 gateway of the lowest-metric default route on the
// link. fsExists reports whether a path exists; Wi-Fi is detected by
// /sys/class/net/<name>/wireless.
func Discover(ctx context.Context, r Runner, fsExists func(string) bool) ([]Link, error) {
	var links []ipLink
	if err := runJSON(ctx, r, &links, "ip", "-j", "-d", "link", "show"); err != nil {
		return nil, err
	}
	var addrs []ipAddr
	if err := runJSON(ctx, r, &addrs, "ip", "-j", "-4", "addr", "show"); err != nil {
		return nil, err
	}
	var routes []ipRoute
	if err := runJSON(ctx, r, &routes, "ip", "-j", "-4", "route", "show", "default"); err != nil {
		return nil, err
	}

	addrOf := map[string]netip.Addr{}
	for _, a := range addrs {
		for _, ai := range a.AddrInfo {
			ip, err := netip.ParseAddr(ai.Local)
			if ai.Family != "inet" || ai.Scope != "global" || err != nil || !ip.Is4() {
				continue
			}
			if _, seen := addrOf[a.IfName]; !seen {
				addrOf[a.IfName] = ip
			}
		}
	}

	type gw struct {
		addr   netip.Addr
		metric int
	}
	gwOf := map[string]gw{}
	for _, rt := range routes {
		ip, err := netip.ParseAddr(rt.Gateway)
		if rt.Dst != "default" || err != nil || !ip.Unmap().Is4() {
			continue
		}
		if cur, ok := gwOf[rt.Dev]; !ok || rt.Metric < cur.metric {
			gwOf[rt.Dev] = gw{ip.Unmap(), rt.Metric}
		}
	}

	var out []Link
	for _, l := range links {
		if skipped(l.IfName) || !ifaceRE.MatchString(l.IfName) {
			continue
		}
		link := Link{
			Name:    l.IfName,
			Up:      slices.Contains(l.Flags, "UP") && slices.Contains(l.Flags, "LOWER_UP"),
			Addr:    addrOf[l.IfName],
			Gateway: gwOf[l.IfName].addr,
		}
		switch {
		case l.LinkInfo != nil && l.LinkInfo.InfoKind == "vlan":
			link.Kind, link.VLANID = "vlan", l.LinkInfo.InfoData.ID
		case fsExists("/sys/class/net/" + l.IfName + "/wireless"):
			link.Kind = "wifi"
		case l.LinkType == "ether" && (l.LinkInfo == nil || l.LinkInfo.InfoKind == ""):
			link.Kind = "ethernet"
		default:
			link.Kind = "other"
		}
		out = append(out, link)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func skipped(name string) bool {
	for _, p := range skipPatterns {
		if ok, _ := path.Match(p, name); ok {
			return true
		}
	}
	return false
}

func runJSON(ctx context.Context, r Runner, v any, name string, args ...string) error {
	stdout, err := r.Run(ctx, "", name, args...)
	if err == nil {
		err = json.Unmarshal([]byte(stdout), v)
	}
	if err != nil {
		return fmt.Errorf("uplink: discover: %s %s: %w", name, strings.Join(args, " "), err)
	}
	return nil
}
