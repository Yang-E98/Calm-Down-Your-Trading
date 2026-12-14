package main

import (
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/provider"
	"testing"
)

func TestRequireLoopback(t *testing.T) {
	for _, v := range []struct {
		addr string
		ok   bool
	}{{"127.0.0.1:11111", true}, {"[::1]:11111", true}, {"localhost:11111", false}, {"192.0.2.1:11111", false}, {"bad", false}} {
		if (requireLoopback(v.addr) == nil) != v.ok {
			t.Error(v)
		}
	}
}
func TestSelectResearchNoFallback(t *testing.T) {
	a := provider.Account{AccountID: "101"}
	b := provider.Account{AccountID: "202"}
	for _, v := range []struct {
		rows []provider.Account
		id   string
		ok   bool
	}{{nil, "", false}, {[]provider.Account{a}, "", true}, {[]provider.Account{a, b}, "", false}, {[]provider.Account{a, b}, "202", true}, {[]provider.Account{a}, "999", false}} {
		_, err := selectResearch(v.rows, v.id)
		if (err == nil) != v.ok {
			t.Error(v, err)
		}
	}
}
