package config

import (
	"context"
	"errors"
	"sync"

	"github.com/whyrusleeping/gollama"
	"github.com/whyrusleeping/ycc/internal/llmhttp"
)

// credentialClient sanitizes provider errors while preserving APIError metadata.
// OAuth's per-turn Apply updates the key when the bearer token rotates or a
// pooled client moves to another account. The replaced key stays redacted too:
// an error raised while a failover swapped tokens may carry either one.
type credentialClient struct {
	*gollama.Client
	mu   sync.Mutex
	keys [2]string // current credential, then the one it replaced
}

func newCredentialClient(c *gollama.Client, key string) *credentialClient {
	return &credentialClient{Client: c, keys: [2]string{key}}
}

// setKey records the credential now installed on the transport.
func (c *credentialClient) setKey(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if key != c.keys[0] {
		c.keys[0], c.keys[1] = key, c.keys[0]
	}
}

func (c *credentialClient) redact(err error) error {
	c.mu.Lock()
	keys := c.keys
	c.mu.Unlock()
	var apiErr *gollama.APIError
	if errors.As(err, &apiErr) {
		apiErr.Body = llmhttp.Redact(apiErr.Body, keys[:]...)
	}
	return llmhttp.RedactError(err, keys[:]...)
}

func (c *credentialClient) TurnCtx(ctx context.Context, opts gollama.RequestOptions) (*gollama.ResponseMessageGenerate, error) {
	resp, err := c.Client.TurnCtx(ctx, opts)
	return resp, c.redact(err)
}

func (c *credentialClient) TurnStreamCtx(ctx context.Context, opts gollama.RequestOptions, onDelta func(string)) (*gollama.ResponseMessageGenerate, error) {
	resp, err := c.Client.TurnStreamCtx(ctx, opts, onDelta)
	return resp, c.redact(err)
}
