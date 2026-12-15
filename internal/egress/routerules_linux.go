package egress

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"syscall"

	"github.com/billet-dev/billet/internal/workspacenet"
)

// routeRulesWhat names the rule dump in its errors.
const routeRulesWhat = "this host's policy rules"

// readRouteRules reads this host's IPv4 policy rules over rtnetlink and judges billet's (#2088), and
// the local table their one predecessor looks in: a unicast route there, a default through a device
// among them, decides a guest's packet before billet's rules, by a way no refusal names.
func readRouteRules() (RouteRules, error) {
	msgs, err := nlDump(syscall.RTM_GETRULE, syscall.AF_INET, routeRulesWhat)
	if err != nil {
		return RouteRules{}, err
	}

	r, err := judgeRules(msgs)
	if err != nil {
		return RouteRules{}, err
	}

	routes, err := nlDump(syscall.RTM_GETROUTE, syscall.AF_INET, routesWhat)
	if err != nil {
		return RouteRules{}, err
	}

	unicast, err := localUnicastRoutes(routes)
	if err != nil {
		return RouteRules{}, err
	}

	if unicast && r.Blocked == "" {
		r.Blocked = "the local table holds a unicast route, which decides before billet's rules"
	}

	return r, nil
}

// localUnicastRoutes says whether the local table holds a unicast route, which the kernel never makes
// there itself: its own are local and broadcast addresses.
func localUnicastRoutes(msgs []nlMessage) (bool, error) {
	for i := range msgs {
		data := msgs[i].data
		if msgs[i].kind != syscall.RTM_NEWROUTE {
			continue
		}

		if len(data) < syscall.SizeofRtMsg {
			return false, errors.New("egress: a route that is shorter than its header")
		}

		family, table, kind := data[0], uint32(data[4]), data[7]

		attrs, err := nlAttrs(data[syscall.SizeofRtMsg:])
		if err != nil {
			return false, fmt.Errorf("egress: read a route's attributes: %w", err)
		}

		for _, a := range attrs {
			if a.kind == syscall.RTA_TABLE {
				if len(a.value) != 4 {
					return false, errors.New("egress: a route's table is not a number")
				}

				table = binary.NativeEndian.Uint32(a.value)
			}
		}

		if family == syscall.AF_INET && kind == syscall.RTN_UNICAST && table == rtTableLocal {
			return true, nil
		}
	}

	return false, nil
}

// The words of a fib_rule_hdr and its attributes (linux/fib_rules.h), which rtnetlink answers a
// rule dump in.
const (
	fibRuleHdrLen = 12

	frActToTbl       = 1
	frActUnreachable = 7

	fibRulePermanent = 0x1
	// fibRuleIifDetached and fibRuleOifDetached mark a rule whose input or output device is not there,
	// which the kernel matches no packet by until it is.
	fibRuleIifDetached = 0x8
	fibRuleOifDetached = 0x10

	fraSrc               = 2
	fraIifname           = 3
	fraPriority          = 6
	fraFwmark            = 10
	fraSuppressIfgroup   = 13
	fraSuppressPrefixlen = 14
	fraTable             = 15
	fraFwmask            = 16
	fraProtocol          = 21

	rtTableMain  = 254
	rtTableLocal = 255

	// noSuppress is the kernel's -1 for a rule that suppresses nothing, as rtnetlink writes it.
	noSuppress = 0xffffffff
)

// policyRule is one rule as a dump says it, kept only in the words the judgement reads.
type policyRule struct {
	pref, table uint32
	action      uint8
	hasMark     bool
	// plain says it selects nothing but, perhaps, a source (src).
	plain bool
	// src is the source it selects, invalid for none.
	src netip.Prefix
	// protocol is who added it (FRA_PROTOCOL), which is how billet's are told from another manager's.
	protocol uint8
	// iif is the input device it selects, "" for none; others says it selects anything but a source and an
	// input device, or matches otherwise than as written (an inversion, a device not there, a destination
	// or a TOS, a suppression).
	iif    string
	others bool
	// detached says its input or output device is not there, so it matches nothing until it is.
	detached bool
}

// readRule reads one rule dump message's body, every attribute: one that does not read is
// could-not-tell, never a rule left out.
func readRule(data []byte) (policyRule, error) {
	if len(data) < fibRuleHdrLen {
		return policyRule{}, errors.New("egress: a policy rule shorter than its header")
	}

	family, dstLen, srcLen, tos, table, action := data[0], data[1], data[2], data[3], data[4], data[7]
	flags := binary.NativeEndian.Uint32(data[8:12])

	if family != syscall.AF_INET {
		return policyRule{}, fmt.Errorf("egress: a policy rule of family %d in an IPv4 dump", family)
	}

	attrs, err := nlAttrs(data[fibRuleHdrLen:])
	if err != nil {
		return policyRule{}, fmt.Errorf("egress: read a policy rule's attributes: %w", err)
	}

	r := policyRule{table: uint32(table), action: action, plain: dstLen == 0 && tos == 0}
	r.others = !r.plain

	// THE KERNEL'S OWN RULES ARE PERMANENT, and that says nothing of what they match; any other flag
	// (an inversion, an interface not there) is a rule this does not take for a plain one. A DEVICE NOT
	// THERE is said apart: such a rule matches nothing until the device comes back.
	if flags&^fibRulePermanent != 0 {
		r.plain = false
	}

	r.detached = flags&(fibRuleIifDetached|fibRuleOifDetached) != 0

	if flags&^(fibRulePermanent|fibRuleIifDetached|fibRuleOifDetached) != 0 {
		r.others = true
	}

	for _, a := range attrs {
		var v uint32

		switch a.kind {
		case fraPriority, fraFwmark, fraFwmask, fraTable, fraSuppressPrefixlen, fraSuppressIfgroup:
			if len(a.value) != 4 {
				return policyRule{}, fmt.Errorf("egress: a policy rule's attribute %d is not a number", a.kind)
			}

			v = binary.NativeEndian.Uint32(a.value)
		}

		switch a.kind {
		case fraPriority:
			r.pref = v
		case fraTable:
			r.table = v
		case fraFwmark, fraFwmask:
			r.hasMark, r.others = true, true
		case fraIifname:
			// THE INPUT DEVICE, NUL-terminated as rtnetlink writes a name: a selector, so no plain rule.
			name, ok := strings.CutSuffix(string(a.value), "\x00")
			if !ok || name == "" || strings.ContainsRune(name, 0) {
				return policyRule{}, errors.New("egress: a policy rule's input device does not read")
			}

			r.iif, r.plain = name, false
		case fraSrc:
			addr, ok := netip.AddrFromSlice(a.value)
			if !ok || !addr.Is4() || srcLen > 32 {
				return policyRule{}, errors.New("egress: a policy rule's source is not an IPv4 network")
			}

			r.src = netip.PrefixFrom(addr, int(srcLen))
		case fraSuppressPrefixlen, fraSuppressIfgroup:
			if v != noSuppress {
				r.plain, r.others = false, true
			}
		case fraProtocol:
			// WHO ADDED IT matches nothing, and says whose it is.
			if len(a.value) != 1 {
				return policyRule{}, errors.New("egress: a policy rule's protocol is not one byte")
			}

			r.protocol = a.value[0]
		default:
			// ANY OTHER SELECTOR (an output interface, a port, a uid range, a goto) narrows what it
			// matches, so it is not a rule this takes for one of its own, nor the local table's.
			r.plain, r.others = false, true
		}
	}

	// A SOURCE LENGTH WITH NO SOURCE, or a source with none, is no rule this reads.
	if (srcLen > 0) != r.src.IsValid() {
		return policyRule{}, errors.New("egress: a policy rule's source does not read")
	}

	return r, nil
}

// judgeRules reads a rule dump's messages in the kernel's order, which is the order they are asked:
// billet's two rules, and anything that would decide a packet before them.
func judgeRules(msgs []nlMessage) (RouteRules, error) {
	var (
		out   RouteRules
		local bool
	)

	block := func(format string, args ...any) {
		if out.Blocked == "" {
			out.Blocked = fmt.Sprintf(format, args...)
		}
	}

	for i := range msgs {
		if msgs[i].kind != syscall.RTM_NEWRULE {
			continue
		}

		r, err := readRule(msgs[i].data)
		if err != nil {
			return RouteRules{}, err
		}

		// BILLET'S: a source and nothing else, its own protocol, and the same source as the other's.
		ours := r.plain && !r.hasMark && r.src.IsValid() && r.src == r.src.Masked() &&
			r.protocol == workspacenet.RouteProtocol && (!out.Source.IsValid() || out.Source == r.src)

		switch {
		case r.pref < workspacenet.RoutePref:
			// ONLY THE KERNEL'S LOOKUP OF THE LOCAL TABLE comes first: anything else ahead decides a
			// guest's packet before billet's rules do.
			if r.pref != 0 || !r.plain || r.src.IsValid() || r.hasMark || r.action != frActToTbl ||
				r.table != rtTableLocal {
				block("a policy rule at priority %d decides before billet's", r.pref)
			} else {
				local = true
			}
		case r.pref == workspacenet.RoutePref:
			if ours && r.action == frActToTbl && r.table == rtTableMain && !out.Main {
				out.Main, out.Source = true, r.src

				continue
			}

			out.Contested = true

			block("another policy rule holds priority %d", r.pref)
		case r.pref == workspacenet.UnreachablePref:
			if ours && r.action == frActUnreachable && !out.Unreachable {
				out.Unreachable, out.Source = true, r.src

				continue
			}

			out.Contested = true

			block("another policy rule holds priority %d", r.pref)
		}
	}

	// THE KERNEL'S LOOKUP OF THE LOCAL TABLE FIRST, SEEN, never taken as there, whether billet's rules are
	// in place or not: without it, the host's own addresses (a guest's resolver, a storage daemon on the
	// host) would be looked up in main or answered unreachable before they are delivered, and the first rule
	// billet added would cut off every guest already running.
	if !local {
		block("no lookup of the local table at priority 0 decides first, as billet's rules need")
	}

	return out, nil
}
