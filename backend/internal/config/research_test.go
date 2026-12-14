package config

import (
	"gopkg.in/yaml.v3"
	"testing"
)

func TestResearchAccountIndependent(t *testing.T) {
	c := Default()
	if err := yaml.Unmarshal([]byte("trd:\n  account_id: '123'\n"), &c); err != nil {
		t.Fatal(err)
	}
	if c.Research.AccountID != "" {
		t.Fatal("inherited simulated account")
	}
	if err := yaml.Unmarshal([]byte("research:\n  account_id: '456'\n"), &c); err != nil {
		t.Fatal(err)
	}
	if c.Research.AccountID != "456" || c.Trd.AccountID != "123" {
		t.Fatal(c.Research, c.Trd)
	}
}
