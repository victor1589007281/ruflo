package remotecontrol

import (
	"crypto/subtle"
	"net"
	"net/http"
	"os"
	"strings"

	"github.com/anthropic/claude-go/pkg/httpauth"
)

// auth.go — /rc/* 内层三重鉴权：Header token → verified principal → ownerKey/ACL 归属。

const (
	authAdminPrincipal  = "admin"
	authWebappAppName   = "webapp"
	authWebappPrincipal = "proxy:webapp"
	authDefaultAdminEnv = "CLAUDE_GO_RC_ADMIN_TOKEN"
)

type authPrincipal struct {
	principal string
	ownerApp  string
	ownerKey  string
	isAdmin   bool
}

// ownerLike 报告调用方是否为会话 owner（admin 恒 true）。
func (p authPrincipal) ownerLike(st *PersistedState) bool {
	if p.isAdmin || p.ownerKey == "" {
		return true
	}
	return st != nil && st.OwnerKey != "" && st.OwnerKey == p.ownerKey
}

type authHTTPError struct {
	status int
	msg    string
	code   string
}

func (e *authHTTPError) Error() string {
	if e.msg != "" {
		return e.msg
	}
	return e.code
}

func authConstEq(a, b string) bool {
	if a == "" || b == "" || len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func authIsLoopbackRemoteAddr(addr string) bool {
	host := strings.TrimSpace(addr)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (m *Manager) authAuthenticate(r *http.Request) (authPrincipal, *authHTTPError) {
	token := httpauth.ExtractToken(r)
	if token == "" {
		return authPrincipal{}, &authHTTPError{status: http.StatusUnauthorized, msg: "unauthorized", code: "unauthorized"}
	}

	if m.deps.Secret != "" {
		if authConstEq(token, m.deps.Secret) {
			return authPrincipal{principal: authAdminPrincipal, isAdmin: true}, nil
		}
		for _, app := range m.deps.Apps {
			if app.Token == "" || !authConstEq(token, app.Token) {
				continue
			}
			if app.App == authWebappAppName {
				raw := strings.TrimSpace(r.Header.Get("X-RC-User"))
				if strings.HasPrefix(raw, "user:") {
					raw = strings.TrimPrefix(raw, "user:")
				}
				if raw == "" {
					return authPrincipal{}, &authHTTPError{status: http.StatusBadRequest, msg: "X-RC-User header is required for webapp proxy", code: "x_rc_user_required"}
				}
				return authPrincipal{
					principal: authWebappPrincipal,
					ownerApp:  authWebappAppName,
					ownerKey:  "user:" + raw,
				}, nil
			}
			return authPrincipal{
				principal: "app:" + app.App,
				ownerApp:  app.App,
				ownerKey:  "app:" + app.App,
			}, nil
		}
		return authPrincipal{}, &authHTTPError{status: http.StatusUnauthorized, msg: "unauthorized", code: "unauthorized"}
	}

	// Secret == ""（httpauth fail-open 模式）：RC 仍强制要求非空 Header token。
	envName := m.deps.Config.AdminTokenEnv
	if envName == "" {
		envName = authDefaultAdminEnv
	}
	envToken := strings.TrimSpace(os.Getenv(envName))
	loopback := authIsLoopbackRemoteAddr(r.RemoteAddr)
	if !loopback {
		if envToken == "" {
			return authPrincipal{}, &authHTTPError{status: http.StatusServiceUnavailable, msg: "RC admin token env is not configured for non-loopback access", code: "rc_admin_token_not_configured"}
		}
		if !authConstEq(token, envToken) {
			return authPrincipal{}, &authHTTPError{status: http.StatusUnauthorized, msg: "unauthorized", code: "unauthorized"}
		}
		return authPrincipal{principal: authAdminPrincipal, isAdmin: true}, nil
	}
	if envToken != "" {
		if !authConstEq(token, envToken) {
			return authPrincipal{}, &authHTTPError{status: http.StatusUnauthorized, msg: "unauthorized", code: "unauthorized"}
		}
	}
	return authPrincipal{principal: authAdminPrincipal, isAdmin: true}, nil
}

func authACLContains(acl []string, ownerKey string) bool {
	if ownerKey == "" {
		return false
	}
	for _, k := range acl {
		if k == ownerKey {
			return true
		}
	}
	return false
}

// authCheckOwner 校验并（首次）绑定 owner。ACL 放行的非 owner 不覆盖 OwnerKey。
// 返回 404 而非 403，避免泄露会话存在性。
func (m *Manager) authCheckOwner(entry *registryEntry, p authPrincipal) (*PersistedState, *authHTTPError) {
	st := entry.te.Snapshot()
	if p.isAdmin || p.ownerKey == "" {
		if _, err := entry.te.BindOwner("", ""); err != nil {
			return nil, &authHTTPError{status: http.StatusInternalServerError, msg: err.Error(), code: "internal_error"}
		}
		return st, nil
	}
	// ACL 成员且不是 owner 本人：直接放行，不覆盖 OwnerKey。
	if st != nil && st.OwnerKey != p.ownerKey && authACLContains(st.ACL, p.ownerKey) {
		return st, nil
	}
	bound, err := entry.te.BindOwner(p.ownerApp, p.ownerKey)
	if err != nil || bound == nil || bound.OwnerKey != p.ownerKey {
		return nil, &authHTTPError{status: http.StatusNotFound, msg: "not found", code: "not_found"}
	}
	return bound, nil
}

func authUnauthorizedHeader(h http.Header) {
	h.Set("WWW-Authenticate", `Bearer realm="claude-go"`)
}
