package k8sclient

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v2"
)

// kubeconfig 结构体只包含本客户端需要的字段（标准 kubeconfig YAML）。
type kubeconfigFile struct {
	CurrentContext string `yaml:"current-context"`
	Clusters       []struct {
		Name    string `yaml:"name"`
		Cluster struct {
			Server                   string `yaml:"server"`
			CertificateAuthority     string `yaml:"certificate-authority"`
			CertificateAuthorityData string `yaml:"certificate-authority-data"`
			InsecureSkipTLSVerify    bool   `yaml:"insecure-skip-tls-verify"`
		} `yaml:"cluster"`
	} `yaml:"clusters"`
	Contexts []struct {
		Name    string `yaml:"name"`
		Context struct {
			Cluster   string `yaml:"cluster"`
			User      string `yaml:"user"`
			Namespace string `yaml:"namespace"`
		} `yaml:"context"`
	} `yaml:"contexts"`
	Users []struct {
		Name string `yaml:"name"`
		User struct {
			Token                 string `yaml:"token"`
			TokenFile             string `yaml:"tokenFile"`
			TokenFileDash         string `yaml:"token-file"`
			ClientCertificate     string `yaml:"client-certificate"`
			ClientCertificateData string `yaml:"client-certificate-data"`
			ClientKey             string `yaml:"client-key"`
			ClientKeyData         string `yaml:"client-key-data"`
		} `yaml:"user"`
	} `yaml:"users"`
}

type resolvedTLS struct {
	caPEM    []byte
	certPEM  []byte
	keyPEM   []byte
	insecure bool
}

// resolveAuth 解析显式 Server 配置或 kubeconfig（context → cluster/user），返回规范化后的 Config 与 server URL。
// 安全约束：返回的任何 error 都不包含 token、client key 或原始凭据字段内容。
func resolveAuth(cfg Config) (Config, *url.URL, resolvedTLS, error) {
	res := cfg
	var rt resolvedTLS

	if cfg.Server != "" {
		rt.insecure = cfg.InsecureSkipTLSVerify
		rt.caPEM = cfg.CAData
		if len(rt.caPEM) == 0 && cfg.CAFile != "" {
			b, err := os.ReadFile(cfg.CAFile)
			if err != nil {
				return res, nil, rt, fmt.Errorf("k8sclient: read CA file: %w", err)
			}
			rt.caPEM = b
		}
		rt.certPEM = cfg.ClientCertData
		if len(rt.certPEM) == 0 && cfg.ClientCertFile != "" {
			b, err := os.ReadFile(cfg.ClientCertFile)
			if err != nil {
				return res, nil, rt, fmt.Errorf("k8sclient: read client cert file: %w", err)
			}
			rt.certPEM = b
		}
		rt.keyPEM = cfg.ClientKeyData
		if len(rt.keyPEM) == 0 && cfg.ClientKeyFile != "" {
			b, err := os.ReadFile(cfg.ClientKeyFile)
			if err != nil {
				return res, nil, rt, fmt.Errorf("k8sclient: read client key file: %w", err)
			}
			rt.keyPEM = b
		}
	} else {
		kcPath := resolveKubeconfigPath(cfg.Kubeconfig)
		if abs, err := filepath.Abs(kcPath); err == nil {
			kcPath = abs
		}
		raw, err := os.ReadFile(kcPath)
		if err != nil {
			return res, nil, rt, fmt.Errorf("k8sclient: read kubeconfig: %w", err)
		}
		var kc kubeconfigFile
		if err := yaml.Unmarshal(raw, &kc); err != nil {
			return res, nil, rt, fmt.Errorf("k8sclient: parse kubeconfig YAML: %w", err)
		}
		baseDir := filepath.Dir(kcPath)

		ctxName := cfg.Context
		if ctxName == "" {
			ctxName = kc.CurrentContext
		}
		res.Context = ctxName
		if ctxName == "" {
			return res, nil, rt, fmt.Errorf("k8sclient: no context specified and kubeconfig %s has no current-context", kcPath)
		}
		ctxIdx := -1
		for i := range kc.Contexts {
			if kc.Contexts[i].Name == ctxName {
				ctxIdx = i
				break
			}
		}
		if ctxIdx < 0 {
			return res, nil, rt, fmt.Errorf("k8sclient: context %q not found in kubeconfig %s", ctxName, kcPath)
		}
		kctx := kc.Contexts[ctxIdx].Context

		if res.Namespace == "" {
			if kctx.Namespace != "" {
				res.Namespace = kctx.Namespace
			} else {
				res.Namespace = "default"
			}
		}

		// cluster 段
		clusterIdx := -1
		for i := range kc.Clusters {
			if kc.Clusters[i].Name == kctx.Cluster {
				clusterIdx = i
				break
			}
		}
		if clusterIdx < 0 {
			return res, nil, rt, fmt.Errorf("k8sclient: cluster %q for context %q not found in kubeconfig", kctx.Cluster, ctxName)
		}
		cl := kc.Clusters[clusterIdx].Cluster
		if cl.Server == "" {
			return res, nil, rt, fmt.Errorf("k8sclient: cluster %q has empty server in kubeconfig", kctx.Cluster)
		}
		res.Server = cl.Server
		rt.insecure = cfg.InsecureSkipTLSVerify || cl.InsecureSkipTLSVerify

		switch {
		case len(cfg.CAData) > 0:
			rt.caPEM = cfg.CAData
		case cfg.CAFile != "":
			b, err := os.ReadFile(cfg.CAFile)
			if err != nil {
				return res, nil, rt, fmt.Errorf("k8sclient: read CA file: %w", err)
			}
			rt.caPEM = b
		case cl.CertificateAuthorityData != "":
			b, err := decodeBase64Field(cl.CertificateAuthorityData)
			if err != nil {
				return res, nil, rt, fmt.Errorf("k8sclient: decode cluster certificate-authority-data: %w", err)
			}
			rt.caPEM = b
		case cl.CertificateAuthority != "":
			b, err := os.ReadFile(resolveRelPath(baseDir, cl.CertificateAuthority))
			if err != nil {
				return res, nil, rt, fmt.Errorf("k8sclient: read cluster certificate-authority: %w", err)
			}
			rt.caPEM = b
		}

		// user 段
		if kctx.User != "" {
			userIdx := -1
			for i := range kc.Users {
				if kc.Users[i].Name == kctx.User {
					userIdx = i
					break
				}
			}
			if userIdx < 0 {
				return res, nil, rt, fmt.Errorf("k8sclient: user %q for context %q not found in kubeconfig", kctx.User, ctxName)
			}
			u := kc.Users[userIdx].User
			res.Token = u.Token
			if res.Token == "" {
				tf := u.TokenFile
				if tf == "" {
					tf = u.TokenFileDash
				}
				if tf != "" {
					b, err := os.ReadFile(resolveRelPath(baseDir, tf))
					if err != nil {
						return res, nil, rt, fmt.Errorf("k8sclient: read user tokenFile: %w", err)
					}
					res.Token = strings.TrimSpace(string(b))
				}
			}
			switch {
			case u.ClientCertificateData != "":
				b, err := decodeBase64Field(u.ClientCertificateData)
				if err != nil {
					return res, nil, rt, fmt.Errorf("k8sclient: decode user client-certificate-data: %w", err)
				}
				rt.certPEM = b
			case u.ClientCertificate != "":
				b, err := os.ReadFile(resolveRelPath(baseDir, u.ClientCertificate))
				if err != nil {
					return res, nil, rt, fmt.Errorf("k8sclient: read user client-certificate: %w", err)
				}
				rt.certPEM = b
			}
			switch {
			case u.ClientKeyData != "":
				b, err := decodeBase64Field(u.ClientKeyData)
				if err != nil {
					return res, nil, rt, fmt.Errorf("k8sclient: decode user client-key-data: %w", err)
				}
				rt.keyPEM = b
			case u.ClientKey != "":
				b, err := os.ReadFile(resolveRelPath(baseDir, u.ClientKey))
				if err != nil {
					return res, nil, rt, fmt.Errorf("k8sclient: read user client-key: %w", err)
				}
				rt.keyPEM = b
			}
		}
		// 显式 cfg 字段覆盖 kubeconfig 对应值
		if cfg.Token != "" {
			res.Token = cfg.Token
		}
		if len(cfg.ClientCertData) > 0 {
			rt.certPEM = cfg.ClientCertData
		}
		if len(cfg.ClientKeyData) > 0 {
			rt.keyPEM = cfg.ClientKeyData
		}
	}

	if res.Namespace == "" {
		res.Namespace = "default"
	}
	if res.UserAgent == "" {
		res.UserAgent = "claude-go-sandbox/2.0"
	}

	u, err := url.Parse(strings.TrimSpace(res.Server))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return res, nil, rt, fmt.Errorf("k8sclient: invalid server URL %q", res.Server)
	}

	if (len(rt.certPEM) == 0) != (len(rt.keyPEM) == 0) {
		return res, nil, rt, fmt.Errorf("k8sclient: client-certificate and client-key must both be provided")
	}
	return res, u, rt, nil
}

func buildTLSConfig(rt resolvedTLS) (*tls.Config, error) {
	tc := &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: rt.insecure,
	}
	if len(rt.caPEM) > 0 {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(rt.caPEM) {
			return nil, fmt.Errorf("k8sclient: CA data contains no valid PEM certificates")
		}
		tc.RootCAs = pool
	}
	if len(rt.certPEM) > 0 && len(rt.keyPEM) > 0 {
		pair, err := tls.X509KeyPair(rt.certPEM, rt.keyPEM)
		if err != nil {
			return nil, fmt.Errorf("k8sclient: load client X509 key pair: %w", err)
		}
		tc.Certificates = []tls.Certificate{pair}
	}
	return tc, nil
}

func resolveKubeconfigPath(cfgPath string) string {
	if cfgPath != "" {
		if p := firstExistingPath(cfgPath); p != "" {
			return p
		}
		return cfgPath
	}
	if env := os.Getenv("KUBECONFIG"); env != "" {
		if p := firstExistingPath(env); p != "" {
			return p
		}
	}
	home, err := os.UserHomeDir()
	if err == nil && home != "" {
		return filepath.Join(home, ".kube", "config")
	}
	return ".kube/config"
}

// firstExistingPath 对 `:` 分隔的多路径取第一个存在的普通文件；单路径原样返回。
func firstExistingPath(list string) string {
	parts := strings.Split(list, ":")
	if len(parts) == 1 {
		return parts[0]
	}
	for _, p := range parts {
		if p == "" {
			continue
		}
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

func resolveRelPath(baseDir, p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(baseDir, p)
}

func decodeBase64Field(s string) ([]byte, error) {
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
	if err != nil {
		// 绝不把输入原样拼进 error（可能为凭据材料）
		return nil, fmt.Errorf("invalid base64 data")
	}
	return b, nil
}
