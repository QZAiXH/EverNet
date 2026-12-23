package core

import (
	"context"
	"errors"
	"log"
	"os"
	"time"
)

type S4TransferPolicy struct {
	Contribute              bool   `json:"contribute"`
	RateLimitBytesPerSecond *int64 `json:"rate_limit_bytes_per_second"`
	CacheQuotaBytes         int64  `json:"cache_quota_bytes"`
	AllowOnBattery          bool   `json:"allow_on_battery"`
	AllowMeteredNetwork     bool   `json:"allow_metered_network"`
	ManualMeteredNetwork    bool   `json:"manual_metered_network,omitempty"`
}

func (p S4TransferPolicy) clone() S4TransferPolicy {
	if p.RateLimitBytesPerSecond != nil {
		rate := *p.RateLimitBytesPerSecond
		p.RateLimitBytesPerSecond = &rate
	}
	return p
}

func (p S4TransferPolicy) rate() int64 {
	if p.RateLimitBytesPerSecond == nil {
		return 0
	}
	return *p.RateLimitBytesPerSecond
}

// The helper accepts only the five original fields and represents unlimited as zero.
func (p S4TransferPolicy) helperRow() S4FileState {
	return S4FileState{"contribute": p.Contribute, "cache_quota_bytes": p.CacheQuotaBytes,
		"rate_limit_bytes_per_second": p.rate(), "allow_on_battery": p.AllowOnBattery, "allow_metered_network": p.AllowMeteredNetwork}
}

const manualNetworkFile = ".manual-metered"

func (c *S4Chat) restorePolicy(ctx context.Context) error {
	if err := c.file(ctx, "get_policy", S4FileState{}, &c.policy); err != nil {
		return err
	}
	if c.policy.rate() == 0 {
		c.policy.RateLimitBytesPerSecond = nil
	}
	flag, err := os.ReadFile(c.path(manualNetworkFile))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	c.policy.ManualMeteredNetwork = string(flag) == "true"
	return nil
}

func (c *S4Chat) setManualNetwork(value bool) error {
	if value {
		return c.write(manualNetworkFile, []byte("true"))
	}
	err := os.Remove(c.path(manualNetworkFile))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func (c *S4Chat) SetS4TransferPolicy(ctx context.Context, p S4TransferPolicy) error {
	if p.CacheQuotaBytes < 0 || p.RateLimitBytesPerSecond != nil && p.rate() <= 0 {
		return errInvalidS3Input
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx.Err() != nil {
		return errS3StaleSession
	}
	changed := p.ManualMeteredNetwork != c.policy.ManualMeteredNetwork
	if changed {
		if err := c.setManualNetwork(p.ManualMeteredNetwork); err != nil {
			return err
		}
	}
	if err := c.file(ctx, "put_policy", p.helperRow(), nil); err != nil {
		if changed {
			return errors.Join(err, c.setManualNetwork(c.policy.ManualMeteredNetwork))
		}
		return err
	}
	if c.policy.Contribute != p.Contribute {
		c.restartSharingLocked()
	}
	c.policy = p.clone()
	c.notifyLocked()
	return c.refreshPolicyLocked(ctx)
}

// Providers return true on battery or metered service. An unavailable
// reading leaves the corresponding automatic restriction inactive.
type PowerStateProvider func() (bool, error)
type NetworkMeteredProvider func() (bool, error)

func (c *S4Chat) refreshPolicyLocked(ctx context.Context) error {
	c.upload.set(c.policy.rate())
	c.downloadRate.set(c.policy.rate())
	reason := ""
	if probe := c.cfg.PowerStateProvider; probe != nil && !c.policy.AllowOnBattery {
		if battery, err := probe(); err == nil && battery {
			reason = "power"
		}
	}
	if !c.policy.AllowMeteredNetwork {
		metered := c.policy.ManualMeteredNetwork
		if probe := c.cfg.NetworkMeteredProvider; probe != nil {
			value, err := probe()
			metered = metered || err == nil && value
		}
		if metered {
			reason = "metered_network"
		}
	}
	if reason != c.pauseReason {
		c.restartSharingLocked()
		c.pauseReason = reason
		c.interruptDownloadsLocked()
	}
	_, err := c.trimLocked(ctx, false)
	return errors.Join(err, c.reconcileSeedsLocked())
}

// Background workers have no synchronous caller. Only emit normalized
// reasons, never source identifiers, local paths or HTTP payloads.
func reportTransferError(err error) {
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, errS3StaleSession) {
		log.Printf("S4 transfer maintenance: %s", s3Reason(err))
	}
}

func (c *S4Chat) watchPolicy() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-ticker.C:
			c.mu.Lock()
			reportTransferError(c.refreshPolicyLocked(c.ctx))
			c.mu.Unlock()
		}
	}
}

func (c *S4Chat) sharingLocked() bool {
	return c.cfg.Seeds != nil && c.policy.Contribute && c.pauseReason == ""
}

// The sharing bit is negotiated at dial time. Reconnect with the existing
// deadline and verified blocks when policy changes on an active transfer.
func (c *S4Chat) restartSharingLocked() {
	if c.cfg.Seeds == nil {
		return
	}
	for _, t := range c.tasks {
		if t.interrupt != nil {
			t.interrupted = true
			t.interrupt()
		}
	}
}
