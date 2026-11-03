package bitrix

import "testing"

func TestIsAuthError(t *testing.T) {
	cases := map[string]bool{
		"invalid_authentication": true,
		"INVALID_CSRF":           true,
		"expired_token":          true,
		"HTTP 500":               false,
		"ACCESS_ERROR_CHAT":      false,
		"":                       false,
	}
	for code, want := range cases {
		if got := isAuthError(code); got != want {
			t.Errorf("isAuthError(%q) = %v, want %v", code, got, want)
		}
	}
}
