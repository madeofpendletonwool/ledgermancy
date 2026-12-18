package plaid

import (
	"errors"
	"testing"
)

// The Accounts page offers Reconnect only for login_required, so every Plaid
// error the user can fix through Link must map to a reconnect code. NO_ACCOUNTS
// was once recorded as a generic 'error', leaving a Capital One item stuck with
// no way back short of unlinking it.
func TestReconnectCode(t *testing.T) {
	cases := []struct {
		err  string
		want string
	}{
		{"get accounts: plaid ITEM_ERROR/ITEM_LOGIN_REQUIRED: the login details have changed", "ITEM_LOGIN_REQUIRED"},
		{"get accounts: plaid ITEM_ERROR/NO_ACCOUNTS: no valid accounts were found for this item", "NO_ACCOUNTS"},
		{"get accounts: plaid API_ERROR/INTERNAL_SERVER_ERROR: try again", ""},
		{"refresh: plaid RATE_LIMIT_EXCEEDED/PRODUCT_TRANSACTIONS_REFRESH: slow down", ""},
	}
	for _, c := range cases {
		if got := reconnectCode(errors.New(c.err)); got != c.want {
			t.Errorf("reconnectCode(%q) = %q, want %q", c.err, got, c.want)
		}
	}
}
