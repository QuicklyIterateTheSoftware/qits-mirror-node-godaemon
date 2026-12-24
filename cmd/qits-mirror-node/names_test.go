package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCheckNames(t *testing.T) {
	for _, c := range []struct {
		name, conf, platform string
		refused              bool
	}{
		{"a server", "# made by docker\nsearch lan\nnameserver 10.0.0.1\n", "https://idp.qits.invalid/idp", false},
		{"no server", "# made by docker\nsearch lan\n#nameserver 10.0.0.1\nnameserver\n", "https://idp.qits.invalid/idp", true},
		{"an empty file", "", "https://idp.qits.invalid/idp", true},
		{"an address needs none", "", "http://127.0.0.1:8080/idp", false},
		{"a name of the hosts file needs none", "", "http://localhost:8080/idp", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			conf := filepath.Join(t.TempDir(), "resolv.conf")
			if err := os.WriteFile(conf, []byte(c.conf), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := checkNames(t.Context(), conf, c.platform); (err != nil) != c.refused {
				t.Errorf("%v", err)
			}
		})
	}
	if err := checkNames(t.Context(), filepath.Join(t.TempDir(), "none"), "https://idp.qits.invalid/idp"); err == nil {
		t.Error("no file is no server either")
	}
}
