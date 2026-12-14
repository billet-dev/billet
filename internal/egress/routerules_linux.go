package egress

import (
	"encoding/binary"
	"errors"
	"fmt"
	"syscall"

	"github.com/billet-dev/billet/internal/workspacenet"
)

// routeRulesWhat names the rule dump in its errors.
const routeRulesWhat = "this host's policy rules"

// readRouteRules reads this host's IPv4 policy rules over rtnetlink and judges billet's (#2088).
func readRouteRules() (RouteRules, error) {
	msgs, err := nlDump(syscall.RTM_GETRULE, syscall.AF_INET, routeRulesWhat)
	if err != nil {
		return RouteRules{}, err
	}

	return judgeRules(msgs)
}

// The words of a fib_rule_hdr and its attributes (linux/fib_rules.h), which rtnetlink answers a
// rule dump in.
const (
	fibRuleHdrLen = 12

	frActToTbl       = 1
	frActUnreachable = 7

	fibRulePermanent = 0x1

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
	fullMask   = 0xffffffff
)

// policyRule is one rule as a dump says it, kept only in the words the judgement reads.
type policyRule struct {
	pref, table uint32
	action      uint8
	mark, mask  uint32
	hasMark     bool
	plain       bool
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

	r := policyRule{table: uint32(table), action: action, plain: dstLen == 0 && srcLen == 0 && tos == 0}

	// THE KERNEL'S OWN RULES ARE PERMANENT, and that says nothing of what they match; any other flag
	// (an inversion, an interface not there) is a rule this does not take for a plain one.
	if flags&^fibRulePermanent != 0 {
		r.plain = false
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
		case fraFwmark:
			r.mark, r.hasMark = v, true
		case fraFwmask:
			r.mask, r.hasMark = v, true
		case fraSuppressPrefixlen, fraSuppressIfgroup:
			if v != noSuppress {
				r.plain = false
			}
		case fraProtocol:
			// WHO ADDED IT matches nothing.
		default:
			// ANY OTHER SELECTOR (an interface, a source, a port, a uid range, a goto) narrows what it
			// matches, so it is not a rule this takes for one of its own, nor the local table's.
			r.plain = false
		}
	}

	return r, nil
}

// judgeRules reads a rule dump's messages in the kernel's order, which is the order they are asked:
// billet's two rules, and anything that would decide a packet before them.
func judgeRules(msgs []nlMessage) (RouteRules, error) {
	var out RouteRules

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

		ours := r.plain && r.hasMark && r.mark == workspacenet.RouteMark && r.mask == fullMask

		switch {
		case r.pref < workspacenet.RoutePref:
			// ONLY THE KERNEL'S LOOKUP OF THE LOCAL TABLE comes first: anything else ahead decides a
			// guest's packet before billet's rules do.
			if r.pref != 0 || !r.plain || r.hasMark || r.action != frActToTbl || r.table != rtTableLocal {
				block("a policy rule at priority %d decides before billet's", r.pref)
			}
		case r.pref == workspacenet.RoutePref:
			if ours && r.action == frActToTbl && r.table == rtTableMain && !out.Main {
				out.Main = true

				continue
			}

			block("another policy rule holds priority %d", r.pref)
		case r.pref == workspacenet.UnreachablePref:
			if ours && r.action == frActUnreachable && !out.Unreachable {
				out.Unreachable = true

				continue
			}

			block("another policy rule holds priority %d", r.pref)
		}
	}

	return out, nil
}
