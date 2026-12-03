package config

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func altBase() Service {
	return Service{Name: "geo", Hosts: []string{"geo.example.com"}, Mode: ModeProxy, Upstream: "http://127.0.0.1:9"}
}

func TestAlternateValidation(t *testing.T) {
	tooLongDesc := strings.Repeat("a", maxAlternateDescription+1)
	tooLongLabel := strings.Repeat("a", maxAlternateLabelLen+1)
	tests := []struct {
		name    string
		mutate  func(c *Config)
		wantErr string // substring; "" = valid
	}{
		{"no alternate is fine", func(_ *Config) {}, ""},
		{"valid", func(c *Config) { c.Services[0].Alternate = &Alternate{Hosts: []string{"geo.cf.example.com"}} }, ""},
		{"valid with label and description", func(c *Config) {
			c.Services[0].Alternate = &Alternate{Hosts: []string{"alt.example.com"}, Label: "Plan B", Description: "line one\nline two"}
		}, ""},
		{"empty hosts", func(c *Config) { c.Services[0].Alternate = &Alternate{} }, "alternate.hosts is required"},
		{"forwardauth rejected", func(c *Config) {
			c.Services[0].Mode = ModeForwardAuth
			c.Services[0].Upstream = ""
			c.Services[0].Alternate = &Alternate{Hosts: []string{"alt.example.com"}}
		}, "alternate requires mode"},
		{"host with port", func(c *Config) { c.Services[0].Alternate = &Alternate{Hosts: []string{"alt.example.com:8443"}} }, "not a valid host"},
		{"host with path", func(c *Config) { c.Services[0].Alternate = &Alternate{Hosts: []string{"alt.example.com/x"}} }, "not a valid host"},
		{"blank host", func(c *Config) { c.Services[0].Alternate = &Alternate{Hosts: []string{"  "}} }, "not a valid host"},
		{"label too long", func(c *Config) {
			c.Services[0].Alternate = &Alternate{Hosts: []string{"alt.example.com"}, Label: tooLongLabel}
		}, "alternate.label"},
		{"description too long", func(c *Config) {
			c.Services[0].Alternate = &Alternate{Hosts: []string{"alt.example.com"}, Description: tooLongDesc}
		}, "alternate.description"},
		{"control character in label", func(c *Config) {
			c.Services[0].Alternate = &Alternate{Hosts: []string{"alt.example.com"}, Label: "a\x00b"}
		}, "alternate.label"},
		{"alternate host equal to own normal host", func(c *Config) {
			c.Services[0].Alternate = &Alternate{Hosts: []string{"geo.example.com"}}
		}, "already used"},
		{"alternate host differs only by case from own normal host", func(c *Config) {
			c.Services[0].Alternate = &Alternate{Hosts: []string{"GEO.Example.COM"}}
		}, "already used"},
		{"alternate host equals another service's normal host", func(c *Config) {
			c.Services = append(c.Services, Service{Name: "other", Hosts: []string{"other.example.com"}, Mode: ModeProxy, Upstream: "http://127.0.0.1:9"})
			c.Services[0].Alternate = &Alternate{Hosts: []string{"other.example.com"}}
		}, "already used by service"},
		{"normal host equals another service's alternate host", func(c *Config) {
			c.Services[0].Alternate = &Alternate{Hosts: []string{"alt.example.com"}}
			c.Services = append(c.Services, Service{Name: "other", Hosts: []string{"alt.example.com"}, Mode: ModeProxy, Upstream: "http://127.0.0.1:9"})
		}, "already used by service \"geo\""},
		{"two services share an alternate host", func(c *Config) {
			c.Services[0].Alternate = &Alternate{Hosts: []string{"alt.example.com"}}
			c.Services = append(c.Services, Service{Name: "other", Hosts: []string{"other.example.com"}, Mode: ModeProxy, Upstream: "http://127.0.0.1:9",
				Alternate: &Alternate{Hosts: []string{"ALT.example.com"}}})
		}, "already used by service \"geo\""},
		{"normal hosts differing only by case collide", func(c *Config) {
			c.Services = append(c.Services, Service{Name: "other", Hosts: []string{"GEO.example.com"}, Mode: ModeProxy, Upstream: "http://127.0.0.1:9"})
		}, "already used"},
		{"group name cannot take the alternate key prefix", func(c *Config) {
			c.Services[0].Group = "alt/geo"
		}, "reserved"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Config{Services: []Service{altBase()}}
			tt.mutate(c)
			err := c.Validate()
			switch {
			case tt.wantErr == "" && err != nil:
				t.Fatalf("Validate: unexpected error %v", err)
			case tt.wantErr != "" && err == nil:
				t.Fatalf("Validate: want error containing %q, got nil", tt.wantErr)
			case tt.wantErr != "" && !strings.Contains(err.Error(), tt.wantErr):
				t.Fatalf("Validate: error %q does not contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestAlternateHostsAreNormalized(t *testing.T) {
	c := &Config{Services: []Service{altBase()}}
	c.Services[0].Alternate = &Alternate{Hosts: []string{"  Geo.CF.Example.com "}, Label: " Plan B "}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := c.Services[0].Alternate.Hosts[0]; got != "geo.cf.example.com" {
		t.Errorf("host = %q, want lower-cased and trimmed", got)
	}
	if got := c.Services[0].Alternate.Label; got != "Plan B" {
		t.Errorf("label = %q, want trimmed", got)
	}
}

// A hodor.yaml written for 0.1.8 has no alternate block: it must load
// exactly as before, with no alternate and no extra state key.
func TestAlternateAbsentInOldConfig(t *testing.T) {
	const old = `
services:
  - name: geo
    hosts: [geo.example.com]
    upstream: http://127.0.0.1:9
    group: games
`
	var c Config
	if err := yaml.Unmarshal([]byte(old), &c); err != nil {
		t.Fatal(err)
	}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if c.Services[0].Alternate != nil {
		t.Fatal("alternate must stay nil")
	}
	keys, names := c.StateKeys()
	if len(keys) != 1 || !keys["games"] || len(names) != 1 {
		t.Errorf("StateKeys = %v / %v, want only the group key", keys, names)
	}
}

func TestAlternateYAMLRoundTrip(t *testing.T) {
	const in = `
services:
  - name: geo
    hosts: [geo.example.com]
    upstream: http://127.0.0.1:9
    alternate:
      hosts: [geo.cf.example.com]
      label: Plan B
      description: otra puerta
`
	var c Config
	if err := yaml.Unmarshal([]byte(in), &c); err != nil {
		t.Fatal(err)
	}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	a := c.Services[0].Alternate
	if a == nil || a.Label != "Plan B" || a.Description != "otra puerta" || a.Hosts[0] != "geo.cf.example.com" {
		t.Fatalf("alternate = %+v", a)
	}
	out, err := yaml.Marshal(c.Services[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "alternate:") {
		t.Errorf("marshaled service lost its alternate:\n%s", out)
	}
}

// The alternate key must differ from every service and group key, and
// exist only while the service declares an alternate.
func TestStateKeys(t *testing.T) {
	c := &Config{Services: []Service{
		{Name: "geo", Hosts: []string{"g.example.com"}, Mode: ModeProxy, Upstream: "http://127.0.0.1:9", Group: "games",
			Alternate: &Alternate{Hosts: []string{"g.alt.example.com"}}},
		{Name: "pipo", Hosts: []string{"p.example.com"}, Mode: ModeProxy, Upstream: "http://127.0.0.1:9"},
	}}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	keys, names := c.StateKeys()
	for _, want := range []string{"games", "pipo", "alt/geo"} {
		if !keys[want] {
			t.Errorf("state key %q missing from %v", want, keys)
		}
	}
	if keys["alt/pipo"] || keys["geo"] {
		t.Errorf("unexpected keys in %v", keys)
	}
	if len(names) != 2 || names["alt/geo"] {
		t.Errorf("service names = %v, want geo and pipo only", names)
	}
	if c.Services[0].StateKey() == c.Services[0].AlternateKey() {
		t.Error("alternate key must not equal the main/group key")
	}
}
