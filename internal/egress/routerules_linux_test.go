package egress

import (
	"encoding/binary"
	"strings"
	"syscall"
	"testing"

	"github.com/billet-dev/billet/internal/workspacenet"
)

// ruleAttr is one attribute of a crafted rule message.
type ruleAttr struct {
	kind  uint16
	value []byte
}

// u32 is a rule attribute's 32-bit value.
func u32(kind uint16, v uint32) ruleAttr {
	b := make([]byte, 4)
	binary.NativeEndian.PutUint32(b, v)

	return ruleAttr{kind, b}
}

// ruleMsg is a rule dump message as rtnetlink writes one: a fib_rule_hdr, then its attributes, each
// padded to four bytes.
func ruleMsg(table, action uint8, flags uint32, attrs ...ruleAttr) nlMessage {
	data := make([]byte, fibRuleHdrLen)
	data[0], data[4], data[7] = syscall.AF_INET, table, action
	binary.NativeEndian.PutUint32(data[8:12], flags)

	for _, a := range attrs {
		n := syscall.SizeofRtAttr + len(a.value)
		head := make([]byte, syscall.SizeofRtAttr)
		binary.NativeEndian.PutUint16(head[0:2], uint16(n))
		binary.NativeEndian.PutUint16(head[2:4], a.kind)
		data = append(data, head...)
		data = append(data, a.value...)
		data = append(data, make([]byte, align4(n)-n)...)
	}

	return nlMessage{kind: syscall.RTM_NEWRULE, data: data}
}

// The rules a host holds, as its kernel writes them (#2088): the local table's lookup, billet's two,
// and a VPN's after them.
var (
	localRule = ruleMsg(rtTableLocal, frActToTbl, fibRulePermanent, u32(fraTable, rtTableLocal),
		u32(fraSuppressPrefixlen, noSuppress), ruleAttr{fraProtocol, []byte{2}})
	billetMain = ruleMsg(rtTableMain, frActToTbl, 0, u32(fraTable, rtTableMain), u32(fraSuppressPrefixlen, noSuppress),
		ruleAttr{fraProtocol, []byte{0}}, u32(fraPriority, workspacenet.RoutePref),
		u32(fraFwmark, workspacenet.RouteMark), u32(fraFwmask, fullMask))
	billetUnreachable = ruleMsg(0, frActUnreachable, 0, u32(fraTable, 0), u32(fraSuppressPrefixlen, noSuppress),
		ruleAttr{fraProtocol, []byte{0}}, u32(fraPriority, workspacenet.UnreachablePref),
		u32(fraFwmark, workspacenet.RouteMark), u32(fraFwmask, fullMask))
	vpnRule = ruleMsg(0, frActToTbl, 0x2, u32(fraTable, 65743), u32(fraSuppressPrefixlen, noSuppress),
		u32(fraPriority, 32765), u32(fraFwmark, 0x100cf), u32(fraFwmask, fullMask))
)

// BILLET'S RULES ARE PROVED ONLY AS IT WRITES THEM, WITH NOTHING BUT THE LOCAL TABLE AHEAD (#2088): a rule
// ahead of them, another at their priority, or one of theirs that matches more narrowly or otherwise
// (an inversion, another mask, an interface, a suppression) decides a guest's packet some other way.
func TestBilletsRouteRulesAreProvedOnlyAsItWritesThem(t *testing.T) {
	t.Parallel()

	ahead := func(pref uint32) nlMessage {
		return ruleMsg(100, frActToTbl, 0, u32(fraTable, 100), u32(fraPriority, pref), u32(fraFwmark, 1),
			u32(fraFwmask, fullMask))
	}

	ours := func(action, table uint8, pref uint32, flags uint32, extra ...ruleAttr) nlMessage {
		attrs := append([]ruleAttr{u32(fraTable, uint32(table)), u32(fraPriority, pref),
			u32(fraFwmark, workspacenet.RouteMark), u32(fraFwmask, fullMask)}, extra...)

		return ruleMsg(table, action, flags, attrs...)
	}

	for name, c := range map[string]struct {
		msgs              []nlMessage
		proved            bool
		main, unreachable bool
		blocked           string
	}{
		"as written, a VPN's after": {
			msgs: []nlMessage{localRule, billetMain, billetUnreachable, vpnRule}, proved: true, main: true, unreachable: true,
		},
		"none":                       {msgs: []nlMessage{localRule, vpnRule}},
		"the lookup alone":           {msgs: []nlMessage{localRule, billetMain, vpnRule}, main: true},
		"the unreachable rule alone": {msgs: []nlMessage{localRule, billetUnreachable}, unreachable: true},
		"another rule ahead": {
			msgs: []nlMessage{localRule, ahead(50), billetMain, billetUnreachable}, main: true, unreachable: true,
			blocked: "priority 50 decides before",
		},
		"another table's lookup at priority 0": {
			msgs: []nlMessage{ahead(0), billetMain, billetUnreachable}, main: true, unreachable: true,
			blocked: "priority 0 decides before",
		},
		"another rule at billet's priority": {
			msgs: []nlMessage{localRule, ahead(uint32(workspacenet.RoutePref)), billetMain, billetUnreachable},
			main: true, unreachable: true, blocked: "holds priority 98",
		},
		"billet's lookup inverted": {
			msgs:        []nlMessage{localRule, ours(frActToTbl, rtTableMain, workspacenet.RoutePref, 0x2), billetUnreachable},
			unreachable: true, blocked: "holds priority 98",
		},
		"billet's lookup in another table": {
			msgs:        []nlMessage{localRule, ours(frActToTbl, 100, workspacenet.RoutePref, 0), billetUnreachable},
			unreachable: true, blocked: "holds priority 98",
		},
		"billet's lookup on one interface": {
			msgs: []nlMessage{localRule, ours(frActToTbl, rtTableMain, workspacenet.RoutePref, 0,
				ruleAttr{3, []byte("bw-0\x00")}), billetUnreachable},
			unreachable: true, blocked: "holds priority 98",
		},
		"billet's lookup suppressing its default": {
			msgs: []nlMessage{localRule, ours(frActToTbl, rtTableMain, workspacenet.RoutePref, 0,
				u32(fraSuppressPrefixlen, 0)), billetUnreachable},
			unreachable: true, blocked: "holds priority 98",
		},
		"billet's unreachable rule a blackhole": {
			msgs: []nlMessage{localRule, billetMain, ours(6, 0, workspacenet.UnreachablePref, 0)},
			main: true, blocked: "holds priority 99",
		},
		"billet's lookup on part of its mark": {
			msgs: []nlMessage{localRule, ruleMsg(rtTableMain, frActToTbl, 0, u32(fraTable, rtTableMain),
				u32(fraPriority, workspacenet.RoutePref), u32(fraFwmark, workspacenet.RouteMark), u32(fraFwmask, 0xffff0000)),
				billetUnreachable},
			unreachable: true, blocked: "holds priority 98",
		},
	} {
		got, err := judgeRules(c.msgs)
		if err != nil {
			t.Errorf("%s: %v", name, err)

			continue
		}

		if got.Proved() != c.proved || got.Main != c.main || got.Unreachable != c.unreachable ||
			(c.blocked == "") != (got.Blocked == "") || !strings.Contains(got.Blocked, c.blocked) {
			t.Errorf("%s: read as %+v (proved %v), want main %v, unreachable %v, blocked %q", name, got, got.Proved(),
				c.main, c.unreachable, c.blocked)
		}
	}

	// A RULE THAT DOES NOT READ IS COULD-NOT-TELL, never a rule left out.
	short := nlMessage{kind: syscall.RTM_NEWRULE, data: []byte{syscall.AF_INET, 0, 0}}
	if _, err := judgeRules([]nlMessage{localRule, short, billetMain, billetUnreachable}); err == nil {
		t.Error("a rule shorter than its header read as none")
	}

	bad := ruleMsg(rtTableMain, frActToTbl, 0, ruleAttr{fraPriority, []byte{98}})
	if _, err := judgeRules([]nlMessage{localRule, bad}); err == nil {
		t.Error("a priority that is not a number read")
	}
}
