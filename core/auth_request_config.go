package core

import (
	"errors"
	"time"

	"go.lumeweb.com/portal/config"
)

// Auth request framework defaults. Loading and delivery are owned by the
// framework's config manager: it merges Defaults() at load time, decodes raw
// values into the registered struct, and consumers retrieve the typed value
// with core.GetServiceConfig[AuthRequestConfig](ctx, serviceID). This concept
// package owns validation only; it derives no environment variable names and
// performs no decoding of its own.
const (
	defaultAuthRequestTTL                  = 5 * time.Minute
	defaultAuthRequestPollInterval         = 2 * time.Second
	defaultAuthRequestPollFailureThreshold = 3
	defaultAuthRequestPollTimeout          = 10 * time.Second
)

var (
	_ config.Defaults  = AuthRequestConfig{}
	_ config.Validator = AuthRequestConfig{}
)

// AuthRequestConfig tunes the auth request framework: how long a request may
// live, how often the poll loop runs, how many consecutive poll failures
// expire a request (fail closed), and how long a single plugin poll may take.
type AuthRequestConfig struct {
	TTL                  time.Duration `config:"ttl"`
	PollInterval         time.Duration `config:"pollInterval"`
	PollFailureThreshold int           `config:"pollFailureThreshold"`
	PollTimeout          time.Duration `config:"pollTimeout"`
}

// Defaults implements config.Defaults so the framework config manager can
// fill unset values at load time.
func (c AuthRequestConfig) Defaults() map[string]any {
	return map[string]any{
		"TTL":                  defaultAuthRequestTTL,
		"PollInterval":         defaultAuthRequestPollInterval,
		"PollFailureThreshold": defaultAuthRequestPollFailureThreshold,
		"PollTimeout":          defaultAuthRequestPollTimeout,
	}
}

// Validate rejects nonsensical values. Zero values mean "unset" and receive
// framework defaults; negative values are invalid.
func (c AuthRequestConfig) Validate() error {
	if c.TTL < 0 {
		return errors.New("auth request ttl must not be negative")
	}
	if c.PollInterval < 0 {
		return errors.New("auth request poll interval must not be negative")
	}
	if c.PollFailureThreshold < 0 {
		return errors.New("auth request poll failure threshold must not be negative")
	}
	if c.PollTimeout < 0 {
		return errors.New("auth request poll timeout must not be negative")
	}
	return nil
}

// withDefaults fills zero values with framework defaults. It is a constructor
// guardrail for embedders and tests that build a manager directly, bypassing
// config delivery; it never overrides explicitly configured values.
func (c AuthRequestConfig) withDefaults() AuthRequestConfig {
	if c.TTL <= 0 {
		c.TTL = defaultAuthRequestTTL
	}
	if c.PollInterval <= 0 {
		c.PollInterval = defaultAuthRequestPollInterval
	}
	if c.PollFailureThreshold <= 0 {
		c.PollFailureThreshold = defaultAuthRequestPollFailureThreshold
	}
	if c.PollTimeout <= 0 {
		c.PollTimeout = defaultAuthRequestPollTimeout
	}
	return c
}
