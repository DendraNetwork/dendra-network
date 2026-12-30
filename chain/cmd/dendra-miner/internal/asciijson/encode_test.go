package asciijson

import "testing"

func TestStringBytes(t *testing.T) {
	const input = "\"\\/<>&~\b\f\n\r\t\x00\x1f\x7f\u0080\u2028\u2029\uffff\U00010000\U0010ffff\xff"
	const want = `"\"\\/<>&~\b\f\n\r\t\u0000\u001f\u007f\u0080\u2028\u2029\uffff\ud800\udc00\udbff\udfff\ufffd"`
	if got := Quote(input); got != want {
		t.Errorf("encoded string = %s", got)
	}
}
