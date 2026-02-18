// Package hotssm provides a thread-safe, TTL-based in-memory cache for AWS SSM
// Parameter Store values, designed for use in AWS Lambda functions. It reduces
// SSM API calls across warm Lambda invocations while keeping values fresh via a
// configurable TTL (default 5 minutes).
package hotssm

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
)

const (
	defaultTTL    = 5 * time.Minute
	ssmBatchLimit = 10 // SSM GetParameters API limit - https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_GetParameters.html
)

// SSMClient is the subset of the SSM APIs used by this package. The real
// *ssm.Client satisfies this interface; a mock can be injected in tests.
type SSMClient interface {
	GetParameter(ctx context.Context, params *ssm.GetParameterInput, optFns ...func(*ssm.Options)) (*ssm.GetParameterOutput, error)
	GetParameters(ctx context.Context, params *ssm.GetParametersInput, optFns ...func(*ssm.Options)) (*ssm.GetParametersOutput, error)
}

type entry struct {
	value     string
	fetchedAt time.Time
}

// SSMCache caches SSM Parameter Store values. It is safe for concurrent use.
type SSMCache struct {
	ssm   SSMClient
	mu    sync.RWMutex
	cache map[string]entry
	ttl   time.Duration
}

// New creates a new SSMCache backed by the given SSM client. The optional ttl
// argument controls how long a cached value is considered fresh before being
// re-fetched, omit it to use the default TTL (5 minutes), or pass 0 to cache
// values for the lifetime of the SSMCache without ever re-fetching.
// Use config.LoadDefaultConfig and ssm.NewFromConfig to obtain a real *ssm.Client.
func New(ssmClient SSMClient, ttl ...time.Duration) *SSMCache {
	t := defaultTTL
	if len(ttl) > 0 {
		t = ttl[0]
	}
	return &SSMCache{
		ssm:   ssmClient,
		cache: make(map[string]entry),
		ttl:   t,
	}
}

// Get retrieves the value of a String parameter. It returns the cached value if
// it is still fresh; otherwise it fetches from SSM and updates the cache.
func (c *SSMCache) Get(ctx context.Context, name string) (string, error) {
	return c.get(ctx, name, false)
}

// GetSecure retrieves the value of a SecureString parameter with KMS decryption.
// It returns the cached value if it is still fresh; otherwise it fetches from
// SSM and updates the cache.
func (c *SSMCache) GetSecure(ctx context.Context, name string) (string, error) {
	return c.get(ctx, name, true)
}

func (c *SSMCache) get(ctx context.Context, name string, withDecryption bool) (string, error) {
	c.mu.RLock()
	e, ok := c.cache[name]
	c.mu.RUnlock()

	if ok && (c.ttl == 0 || time.Since(e.fetchedAt) < c.ttl) {
		return e.value, nil
	}

	out, err := c.ssm.GetParameter(ctx, &ssm.GetParameterInput{
		Name:           aws.String(name),
		WithDecryption: aws.Bool(withDecryption),
	})
	if err != nil {
		return "", fmt.Errorf("hotssm: get parameter %q: %w", name, err)
	}
	if out.Parameter == nil {
		return "", fmt.Errorf("hotssm: get parameter %q: SSM returned an empty response", name)
	}

	value := aws.ToString(out.Parameter.Value)

	c.mu.Lock()
	c.cache[name] = entry{value: value, fetchedAt: time.Now()}
	c.mu.Unlock()

	return value, nil
}

// Prefetch loads multiple String parameters into the cache in batched SSM API
// calls (up to 10 names per call, the SSM API maximum). It returns an error if
// the SSM call fails or if any of the requested names are invalid.
func (c *SSMCache) Prefetch(ctx context.Context, names ...string) error {
	return c.prefetch(ctx, false, names...)
}

// PrefetchSecure loads multiple SecureString parameters into the cache with KMS
// decryption, in batched SSM API calls.
func (c *SSMCache) PrefetchSecure(ctx context.Context, names ...string) error {
	return c.prefetch(ctx, true, names...)
}

func (c *SSMCache) prefetch(ctx context.Context, withDecryption bool, names ...string) error {
	if len(names) == 0 {
		return nil
	}

	for i := 0; i < len(names); i += ssmBatchLimit {
		end := i + ssmBatchLimit
		if end > len(names) {
			end = len(names)
		}
		batch := names[i:end]

		out, err := c.ssm.GetParameters(ctx, &ssm.GetParametersInput{
			Names:          batch,
			WithDecryption: aws.Bool(withDecryption),
		})
		if err != nil {
			return fmt.Errorf("hotssm: prefetch parameters: %w", err)
		}

		if len(out.InvalidParameters) > 0 {
			return fmt.Errorf("hotssm: invalid parameters: [%s]", strings.Join(out.InvalidParameters, ", "))
		}

		now := time.Now()
		c.mu.Lock()
		for _, p := range out.Parameters {
			c.cache[aws.ToString(p.Name)] = entry{value: aws.ToString(p.Value), fetchedAt: now}
		}
		c.mu.Unlock()
	}

	return nil
}

// Invalidate removes one or more entries from the cache, forcing them to be
// re-fetched from SSM on the next Get or GetSecure call.
func (c *SSMCache) Invalidate(names ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, name := range names {
		delete(c.cache, name)
	}
}

// InvalidateAll clears the entire cache. All subsequent calls will fetch fresh
// values from SSM.
func (c *SSMCache) InvalidateAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cache = make(map[string]entry)
}
