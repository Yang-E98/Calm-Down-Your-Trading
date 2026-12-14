package opend

import "testing"

func TestKeepaliveStrikeClosesOnThirdFailure(t *testing.T) {
	n, closeNow := keepaliveStrike(0, true)
	if n != 1 || closeNow {
		t.Fatalf("1st fail: n=%d close=%v", n, closeNow)
	}
	n, closeNow = keepaliveStrike(n, true)
	if n != 2 || closeNow {
		t.Fatalf("2nd fail: n=%d close=%v", n, closeNow)
	}
	n, closeNow = keepaliveStrike(n, true)
	if n != 3 || !closeNow {
		t.Fatalf("3rd fail 应关闭: n=%d close=%v", n, closeNow)
	}
	n, closeNow = keepaliveStrike(2, false)
	if n != 0 || closeNow {
		t.Fatalf("成功应清零: n=%d close=%v", n, closeNow)
	}
}
