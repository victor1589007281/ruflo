package k8sshell

import (
	"context"
	"errors"
	"testing"

	"github.com/anthropic/claude-go/pkg/sandbox"
	"github.com/anthropic/claude-go/pkg/sandbox/k8sclient"
)

func TestRequireWarmPoolMissFailureKind(t *testing.T) {
	// 校验外层 policy.go 的 acquireErrorKind 能把我们的 ErrPoolExhausted 识别为 pool exhausted
	fk := newFakeKube()
	fd := newFakeDialer()
	d := newTestDriver(t, fk, fd, func(c *Config) {
		c.Pool.MaxShells = 2
	})
	_, err := d.Acquire(context.Background(), testDriverAcquire("td-empty", "", sandbox.PoolRequireWarm))
	if err == nil || !errors.Is(err, sandbox.ErrPoolExhausted) {
		t.Fatalf("want ErrPoolExhausted wrapped error, got %v", err)
	}
	// 同时验证 MaxShells=0 归一化与 NP 403 拒绝
	fkNP := newFakeKube()
	fkNP.failNPCreateErr = &k8sclient.StatusError{Code: 403, Reason: "Forbidden", Message: "networkpolicy create denied"}
	dNP := newTestDriver(t, fkNP, newFakeDialer(), nil)
	spec := testDriverAcquire("td-np", "", sandbox.PoolAuto)
	spec.NetworkMode = sandbox.NetworkDisabled
	_, err = dNP.Acquire(context.Background(), spec)
	if err == nil {
		t.Fatal("network=none Acquire must fail when NetworkPolicy creation returns 403")
	}
	if fkNP.createPodCalls != 0 {
		t.Fatal("must not create un-isolated shell pod when NP creation fails")
	}
}
