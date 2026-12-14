package opend

import (
	"testing"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/provider"
)

func TestEligibleResearchREALUS(t *testing.T) {
	us := []string{"US"}
	hkus := []string{"HK", "US"}
	cases := []struct {
		env, status, sim string
		auth             []string
		want             bool
	}{
		{"REAL", "ACTIVE", "", us, true},
		{"REAL", "ACTIVE", "STOCK", hkus, true},
		{"REAL", "DISABLED", "", us, false},
		{"SIMULATE", "ACTIVE", "STOCK", us, false},
		{"REAL", "ACTIVE", "", []string{"HK"}, false},
	}
	for _, tc := range cases {
		a := provider.Account{AccountID: "1", TrdEnv: tc.env, AccStatus: tc.status, SimAccType: tc.sim, TrdMarketAuth: tc.auth}
		if got := EligibleResearchREALUS(a); got != tc.want {
			t.Errorf("%s/%s/%v: got %v want %v", tc.env, tc.status, tc.auth, got, tc.want)
		}
	}
}

func TestClassifyCodeShapeDoesNotClaimType(t *testing.T) {
	if ClassifyCodeShape("AAPL") != CodeShapeSimple {
		t.Fatal("AAPL")
	}
	if ClassifyCodeShape("BRK.B") != CodeShapeClassShare {
		t.Fatal("BRK.B")
	}
	if ClassifyCodeShape("AAPL250117C00150000") != CodeShapeOther {
		t.Fatal("option-like still other, not a type claim")
	}
	if ClassifyCodeShape("AAPL 250117C00150000") != CodeShapeOther {
		t.Fatal("spaced still other")
	}
}

func TestCompareValProduct(t *testing.T) {
	if compareValProduct(4200, 10*420) != "within_tolerance" {
		t.Fatal("exact")
	}
	if compareValProduct(100, 50) != "mismatch" {
		t.Fatal("mismatch")
	}
}
