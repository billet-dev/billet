package config

import (
	"strings"
	"testing"
)

// keySentinel stands for key material an operator pasted where a path belongs: no refusal may quote it.
const keySentinel = "KEYSENTINELbase64bytes"

// A KEY PASTED AS A KEY PATH IS REFUSED BY ITS FIELD ALONE (#2015), for every App, and no refusal quotes it,
// whatever else in the config is wrong.
func TestAKeyPastedAsAPathIsRefusedUnquoted(t *testing.T) {
	t.Parallel()

	pem := "|\n    -----BEGIN RSA PRIVATE KEY-----\n    " + keySentinel + "\n    -----END RSA PRIVATE KEY-----\n"
	for name, tc := range map[string]struct{ body, want string }{
		"the runner App": {strings.Replace(validConfig, "  private_key_path: /etc/billet/app.pem\n",
			"  private_key_path: "+pem, 1), "github.private_key_path is not a path"},
		"a workspaces App": {withWorkspacesApp(t, "  workspaces_app:\n    app_id: 777\n    installation_id: 888\n"+
			"    private_key_path: "+strings.ReplaceAll(pem, "\n    ", "\n      ")), "github.workspaces_app.private_key_path is not a path"},
		"a comments App": {withWorkspacesApp(t, "  comments_app:\n    app_id: 999\n    installation_id: 1000\n"+
			"    private_key_path: "+strings.ReplaceAll(pem, "\n    ", "\n      ")), "github.comments_app.private_key_path is not a path"},
		"one line with a header": {strings.Replace(validConfig, "  private_key_path: /etc/billet/app.pem\n",
			"  private_key_path: \"-----BEGIN PRIVATE KEY----- "+keySentinel+"\"\n", 1), "github.private_key_path is not a path"},
		"one line, a PEM header alone": {strings.Replace(validConfig, "  private_key_path: /etc/billet/app.pem\n",
			"  private_key_path: \"-----BEGIN OPENSSH KEY----- "+keySentinel+"\"\n", 1), "github.private_key_path is not a path"},
		"one line, PRIVATE KEY alone": {strings.Replace(validConfig, "  private_key_path: /etc/billet/app.pem\n",
			"  private_key_path: \"RSA PRIVATE KEY "+keySentinel+"\"\n", 1), "github.private_key_path is not a path"},
	} {
		// AND SOMETHING ELSE WRONG BESIDE IT, which a refusal could quote the path in.
		body := strings.Replace(tc.body, "server:\n", "server:\n  bogus_field_for_this_test: 1\n", 1)
		_, err := Load(writeConfig(t, tc.body))
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), keySentinel) {
			t.Errorf("%s: %v; want it refused by its field, the key never quoted", name, err)
		}
		if _, err := Load(writeConfig(t, body)); err != nil && strings.Contains(err.Error(), keySentinel) {
			t.Errorf("%s beside another fault: the refusal quotes the key: %v", name, err)
		}
	}

	if _, err := Load(writeConfig(t, validConfig)); err != nil {
		t.Errorf("a key path that is a path: %v", err)
	}
}
