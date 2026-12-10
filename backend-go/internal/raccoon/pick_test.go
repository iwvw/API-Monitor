package raccoon

// 本文件覆盖账号选号：过期但可续期的账号必须进循环，否则整轮选号会变成
// 「没有可用账号」，既没人去刷新 token，也看不到真实的上游错误。

import (
	"testing"
	"time"
)

// TestPickAccountPrefersRefreshable 验证第一轮优先挑「过期但有 refresh token」的账号。
func TestPickAccountPrefersRefreshable(t *testing.T) {
	s := &Service{cooldownUntil: map[string]time.Time{}}
	s.settings = Settings{
		Enabled:         true,
		AccountStrategy: "first",
		Accounts: []Account{
			// 排在最前、已过期、没有 refresh token：修复前会把整轮选号直接刷空。
			{ID: "acct-dead", AccessToken: "a", ExpiresAtMS: 1},
			// 已过期但有 refresh token：应该被选中去走续期。
			{ID: "acct-refresh", AccessToken: "b", RefreshToken: "r", ExpiresAtMS: 1},
		},
	}
	acc, ok := s.pickAccount(nil)
	if !ok || acc.ID != "acct-refresh" {
		t.Fatalf("pickAccount = %+v, %v; want acct-refresh", acc, ok)
	}
}

// TestPickAccountFallsBackToUnrefreshable 验证没有可续期账号时才回退到无 refresh token 的过期账号，
// 这样调用方能拿到清晰的上游错误，而不是「没有可用账号」。
func TestPickAccountFallsBackToUnrefreshable(t *testing.T) {
	s := &Service{cooldownUntil: map[string]time.Time{}}
	s.settings = Settings{
		Enabled:         true,
		AccountStrategy: "first",
		Accounts: []Account{
			{ID: "acct-dead", AccessToken: "a", ExpiresAtMS: 1},
		},
	}
	acc, ok := s.pickAccount(nil)
	if !ok || acc.ID != "acct-dead" {
		t.Fatalf("pickAccount = %+v, %v; want acct-dead", acc, ok)
	}
}
