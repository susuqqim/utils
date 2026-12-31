package upstream

import (
	"fmt"
	"testing"
)

func TestRequiresLogin(t *testing.T) {
	for _, tc := range []struct {
		status         int
		msg, challenge string
		want           bool
	}{
		{401, "", "Session has been revoked, please login again", true},
		{401, "12153: invalid_grant: refresh token revoked", "", true},
		{401, "", "Session has been revoked", false},
		{401, "invalid_token", "", false},
		{401, "please login again", "", false},
		{503, "Session has been revoked, please login again", "", false},
	} {
		err := fmt.Errorf("upstream: %w", &Error{Status: tc.status, Msg: tc.msg, Challenge: tc.challenge})
		if got := RequiresLogin(err); got != tc.want {
			t.Errorf("%+v: got %v", tc, got)
		}
	}
}
