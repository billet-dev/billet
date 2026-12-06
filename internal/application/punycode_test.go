package application

import "testing"

// THE LABELS A BROWSER WRITES ARE KEPT, and every other xn-- label is refused: one that does
// not decode, decodes only to ASCII, to a capital or a symbol, or is not the canonical
// encoding of what it decodes to. RFC 3492's own sample strings and common names are the
// vectors.
func TestAPunycodeLabelIsTheOneABrowserWrites(t *testing.T) {
	for _, label := range []string{
		"xn--bcher-kva",                // bücher
		"xn--mnchen-3ya",               // münchen
		"xn--4ca",                      // ä
		"xn--wgv71a119e",               // 日本語
		"xn--fsqu00a",                  // 例子
		"xn--p1ai",                     // рф
		"xn--80ak6aa92e",               // испытание
		"xn--zckzah",                   // テスト
		"xn--ihqwcrb4cv8a8dqg056pqjye", // RFC 3492's Chinese (simplified) sample
	} {
		if !punycodeLabel(label) {
			t.Errorf("punycodeLabel(%q) = false, want it kept", label)
		}
	}

	for _, label := range []string{
		"xn--",           // nothing after it
		"xn--abc-",       // ASCII only
		"xn--7ba",        // Ä, a capital
		"xn--zzzzzz",     // decodes past what a name holds
		"xn--a",          // a lone digit that ends nothing
		"xn--bcher-kva9", // not the canonical encoding
		"xn--BCHER-KVA",  // capitals are not read here (the caller lower-cases first)
		"xn--bcher-kv_a",
		"xn--ls8h", // a symbol, not a letter
	} {
		if punycodeLabel(label) {
			t.Errorf("punycodeLabel(%q) = true, want a refusal", label)
		}
	}
}

// ENCODING WHAT A LABEL DECODES TO GIVES THE SAME LABEL BACK, for each kept vector.
func TestPunycodeRoundTrips(t *testing.T) {
	for _, body := range []string{"bcher-kva", "mnchen-3ya", "wgv71a119e", "p1ai", "80ak6aa92e"} {
		runes, err := punyDecode(body)
		if err != nil {
			t.Fatalf("decode %q: %v", body, err)
		}

		if again, err := punyEncode(runes); err != nil || again != body {
			t.Errorf("%q decoded to %q and encoded to %q, %v", body, string(runes), again, err)
		}
	}
}
