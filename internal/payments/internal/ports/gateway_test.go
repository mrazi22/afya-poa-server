package ports_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/mrazi22/afya-poa-server/internal/payments/internal/ports"
)

func creds() ports.Credentials {
	return ports.Credentials{Shortcode: "174379", ShortcodeType: "PAYBILL", ConsumerKey: "KEY-abc123", ConsumerSecret: "SECRET-def456", Passkey: "PASSKEY-ghi789"}
}

// A clinic's Daraja credentials must not reach a log line, an error message or an event, however they are printed.
func TestCredentialsShowNoSecretHoweverTheyArePrinted(t *testing.T) {
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("loaded", "creds", creds())
	slog.New(slog.NewTextHandler(&buf, nil)).Info("loaded", "creds", creds())
	j, err := json.Marshal(struct{ C ports.Credentials }{creds()})
	if err != nil {
		t.Fatal(err)
	}
	pc := &ports.Credentials{}
	*pc = creds()
	outputs := []string{
		fmt.Sprint(creds()), fmt.Sprintf("%v", creds()), fmt.Sprintf("%+v", creds()), fmt.Sprintf("%#v", creds()),
		fmt.Sprintf("%s", creds()), fmt.Sprintf("%v", pc), fmt.Sprintf("%+v", []ports.Credentials{creds()}), fmt.Errorf("load: %v", creds()).Error(),
		string(j), buf.String(),
	}
	for i, out := range outputs {
		for _, secret := range []string{"KEY-abc123", "SECRET-def456", "PASSKEY-ghi789"} {
			if strings.Contains(out, secret) {
				t.Errorf("output %d shows %s: %s", i, secret, out)
			}
		}
		if !strings.Contains(out, "174379") {
			t.Errorf("output %d lost the shortcode, which is public and useful to a log reader: %s", i, out)
		}
	}
}
