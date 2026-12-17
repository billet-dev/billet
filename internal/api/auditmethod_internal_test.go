package api

import "testing"

// A KEY'S USE IS READ BY ITS METHOD AND STATUS ALONE (#2111): a method HTTP defines, or OTHER, and a status of
// three digits; anything else is answered as no method at all, never as a word the document does not name.
func TestAKeysUseIsReadByItsMethodAndStatus(t *testing.T) {
	t.Parallel()

	for detail, want := range map[string]struct {
		method AuditMethod
		status int
	}{
		"GET 200":     {AuditMethodGet, 200},
		"DELETE 404":  {AuditMethodDelete, 404},
		"OTHER 405":   {AuditMethodOther, 405},
		"BREW 418":    {"", 0},
		"get 200":     {"", 0},
		"GET":         {"", 0},
		"GET 99":      {"", 0},
		"GET 1000":    {"", 0},
		"GET two":     {"", 0},
		"OPTIONS 204": {AuditMethodOptions, 204},
	} {
		method, status := keyUseOf(detail)
		if method != want.method || status != want.status {
			t.Errorf("keyUseOf(%q) = %q, %d; want %q, %d", detail, method, status, want.method, want.status)
		}
	}

	// EVERY METHOD THE DOCUMENT NAMES IS READ, with its status.
	for _, m := range []AuditMethod{AuditMethodGet, AuditMethodHead, AuditMethodPost, AuditMethodPut,
		AuditMethodPatch, AuditMethodDelete, AuditMethodOptions, AuditMethodOther} {
		if method, status := keyUseOf(string(m) + " 201"); method != m || status != 201 {
			t.Errorf("keyUseOf(%q) = %q, %d; want %q, 201", string(m)+" 201", method, status, m)
		}
	}
}
