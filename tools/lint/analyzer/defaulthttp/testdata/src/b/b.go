package b

import "net/http"

// JUDGED THOUGH NOTHING HERE SERVES THROUGH httptest: a package that imports this one may.
func read() *http.Client {
	return &http.Client{} // want `an http.Client with no Transport`
}
