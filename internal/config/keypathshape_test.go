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
		"a line feed alone": {strings.Replace(validConfig, "  private_key_path: /etc/billet/app.pem\n",
			"  private_key_path: \"/etc/"+keySentinel+"\\n.pem\"\n", 1), "github.private_key_path is not a path"},
		"a carriage return alone": {strings.Replace(validConfig, "  private_key_path: /etc/billet/app.pem\n",
			"  private_key_path: \"/etc/"+keySentinel+"\\r.pem\"\n", 1), "github.private_key_path is not a path"},
		"a NUL alone": {strings.Replace(validConfig, "  private_key_path: /etc/billet/app.pem\n",
			"  private_key_path: \"/etc/"+keySentinel+"\\0.pem\"\n", 1), "github.private_key_path is not a path"},
		// A TARGET NAMED BY THE KEY ITSELF, through an alias: said by its index, never its name.
		"a target named by its pasted key": {strings.Replace(validConfig, "github:\n", "targets:\n"+
			"  - name: &k \"-----BEGIN PRIVATE KEY----- "+keySentinel+"\"\n    org: acme\n    app_id: 1\n"+
			"    installation_id: 2\n    private_key_path: *k\ngithub:\n", 1), "targets[0].private_key_path is not a path"},
		// BESIDE A RULE THAT QUOTES THE PATH: two Apps naming one key path are refused by a rule that prints it.
		"two Apps naming one pasted key": {withWorkspacesApp(t, "  workspaces_app:\n    app_id: 777\n"+
			"    installation_id: 888\n    private_key_path: \"-----BEGIN PRIVATE KEY----- "+keySentinel+"\"\n"+
			"  comments_app:\n    app_id: 999\n    installation_id: 1000\n"+
			"    private_key_path: \"-----BEGIN PRIVATE KEY----- "+keySentinel+"\"\n"),
			"github.comments_app.private_key_path is not a path"},
	} {
		_, err := Load(writeConfig(t, tc.body))
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), keySentinel) {
			t.Errorf("%s: %v; want it refused by its field, the key never quoted", name, err)
		}
	}

	if _, err := Load(writeConfig(t, validConfig)); err != nil {
		t.Errorf("a key path that is a path: %v", err)
	}
}
