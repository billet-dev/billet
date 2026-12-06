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
		"xn--",            // nothing after it
		"xn--abc-",        // ASCII only
		"xn--7ba",         // Ä, a capital
		"xn--zzzzzz",      // an encoding that runs out of digits
		"xn--a",           // U+0080, which is no letter
		"xn--bcher-kva9",  // runs out of digits
		"xn---4ca",        // ä, but not its canonical encoding (an empty basic part written)
		"xn---tda",        // ü, the same
		"xn--99999999999", // a delta past any code point
		"xn--ywa",         // U+039A, a capital
		"xn--lsa",         // U+0301, a lone combining mark, which no label begins with
		"xn----0fa",       // -ä, beginning with a hyphen
		"xn----zfa",       // ä-, ending with a hyphen
		"xn--xn---ooa",    // xn--ä, two hyphens third and fourth
		"xn--BCHER-KVA",   // capitals are not read here (the caller lower-cases first)
		"xn--bcher-kv_a",
		"xn--ls8h", // a symbol, not a letter
	} {
		if punycodeLabel(label) {
			t.Errorf("punycodeLabel(%q) = true, want a refusal", label)
		}
	}
}

// THE DECODER READS RFC 3492'S OWN SAMPLES, so an encoder and a decoder wrong alike cannot
// agree with each other and pass.
func TestPunycodeDecodesTheRFCsSamples(t *testing.T) {
	for body, want := range map[string]string{
		"bcher-kva":                "bücher",
		"ihqwcrb4cv8a8dqg056pqjye": "他们为什么不说中文",
		"4ca":                      "ä",
	} {
		if got, err := punyDecode(body); err != nil || string(got) != want {
			t.Errorf("punyDecode(%q) = %q, %v; want %q", body, string(got), err, want)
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
