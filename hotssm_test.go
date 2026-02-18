package hotssm_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/pedrocarrico/hotssm"
)

const (
	testParam     = "/my/param"
	unexpectedErr = "unexpected error: %v"
)

type mockSSMClient struct {
	mu sync.Mutex

	getParameterFunc  func(ctx context.Context, input *ssm.GetParameterInput) (*ssm.GetParameterOutput, error)
	getParametersFunc func(ctx context.Context, input *ssm.GetParametersInput) (*ssm.GetParametersOutput, error)

	getParameterCalls  []*ssm.GetParameterInput
	getParametersCalls []*ssm.GetParametersInput
}

func (m *mockSSMClient) GetParameter(ctx context.Context, input *ssm.GetParameterInput, _ ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	m.mu.Lock()
	m.getParameterCalls = append(m.getParameterCalls, input)
	fn := m.getParameterFunc
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, input)
	}
	return nil, fmt.Errorf("no GetParameter handler configured")
}

func (m *mockSSMClient) GetParameters(ctx context.Context, input *ssm.GetParametersInput, _ ...func(*ssm.Options)) (*ssm.GetParametersOutput, error) {
	m.mu.Lock()
	m.getParametersCalls = append(m.getParametersCalls, input)
	fn := m.getParametersFunc
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, input)
	}
	return nil, fmt.Errorf("no GetParameters handler configured")
}

func (m *mockSSMClient) getParameterCallCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.getParameterCalls)
}

func (m *mockSSMClient) getParametersCallCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.getParametersCalls)
}

func paramOutput(name, value string) *ssm.GetParameterOutput {
	return &ssm.GetParameterOutput{
		Parameter: &ssmtypes.Parameter{
			Name:  aws.String(name),
			Value: aws.String(value),
		},
	}
}

func paramsOutput(params map[string]string, invalid ...string) *ssm.GetParametersOutput {
	out := &ssm.GetParametersOutput{InvalidParameters: invalid}
	for k, v := range params {
		out.Parameters = append(out.Parameters, ssmtypes.Parameter{
			Name:  aws.String(k),
			Value: aws.String(v),
		})
	}
	return out
}

func TestGetCacheMissFetchesFromSSM(t *testing.T) {
	mock := &mockSSMClient{
		getParameterFunc: func(_ context.Context, input *ssm.GetParameterInput) (*ssm.GetParameterOutput, error) {
			return paramOutput(aws.ToString(input.Name), "secret-value"), nil
		},
	}
	c := hotssm.New(mock)

	val, err := c.Get(context.Background(), testParam)
	if err != nil {
		t.Fatalf(unexpectedErr, err)
	}
	if val != "secret-value" {
		t.Errorf("got %q, want %q", val, "secret-value")
	}
	if mock.getParameterCallCount() != 1 {
		t.Errorf("expected 1 SSM call, got %d", mock.getParameterCallCount())
	}
}

func TestGetCacheHitNoSSMCall(t *testing.T) {
	mock := &mockSSMClient{
		getParameterFunc: func(_ context.Context, input *ssm.GetParameterInput) (*ssm.GetParameterOutput, error) {
			return paramOutput(aws.ToString(input.Name), "secret-value"), nil
		},
	}
	c := hotssm.New(mock)
	ctx := context.Background()

	// First call populates the cache.
	if _, err := c.Get(ctx, testParam); err != nil {
		t.Fatalf("first Get failed: %v", err)
	}
	// Second call should hit the cache.
	val, err := c.Get(ctx, testParam)
	if err != nil {
		t.Fatalf("second Get failed: %v", err)
	}
	if val != "secret-value" {
		t.Errorf("got %q, want %q", val, "secret-value")
	}
	if mock.getParameterCallCount() != 1 {
		t.Errorf("expected 1 SSM call total, got %d", mock.getParameterCallCount())
	}
}

func TestGetCacheExpiryRefetches(t *testing.T) {
	callCount := 0
	mock := &mockSSMClient{
		getParameterFunc: func(_ context.Context, input *ssm.GetParameterInput) (*ssm.GetParameterOutput, error) {
			callCount++
			return paramOutput(aws.ToString(input.Name), fmt.Sprintf("value-%d", callCount)), nil
		},
	}
	c := hotssm.New(mock, 50*time.Millisecond)
	ctx := context.Background()

	val1, err := c.Get(ctx, testParam)
	if err != nil {
		t.Fatalf(unexpectedErr, err)
	}
	time.Sleep(100 * time.Millisecond) // let TTL expire
	val2, err := c.Get(ctx, testParam)
	if err != nil {
		t.Fatalf(unexpectedErr, err)
	}

	if val1 == val2 {
		t.Error("expected a re-fetch after TTL expiry, but got the same value")
	}
	if mock.getParameterCallCount() != 2 {
		t.Errorf("expected 2 SSM calls, got %d", mock.getParameterCallCount())
	}
}

func TestGetNilParameterReturnsError(t *testing.T) {
	mock := &mockSSMClient{
		getParameterFunc: func(_ context.Context, _ *ssm.GetParameterInput) (*ssm.GetParameterOutput, error) {
			return &ssm.GetParameterOutput{Parameter: nil}, nil
		},
	}
	c := hotssm.New(mock)

	_, err := c.Get(context.Background(), testParam)
	if err == nil {
		t.Fatal("expected an error for nil Parameter in response, got nil")
	}
}

func TestGetSSMErrorPropagated(t *testing.T) {
	mock := &mockSSMClient{
		getParameterFunc: func(_ context.Context, _ *ssm.GetParameterInput) (*ssm.GetParameterOutput, error) {
			return nil, errors.New("ssm unavailable")
		},
	}
	c := hotssm.New(mock)

	_, err := c.Get(context.Background(), testParam)
	if err == nil {
		t.Fatal("expected an error, got nil")
	}
}

func TestGetSecureSendsWithDecryption(t *testing.T) {
	var capturedDecryption bool
	mock := &mockSSMClient{
		getParameterFunc: func(_ context.Context, input *ssm.GetParameterInput) (*ssm.GetParameterOutput, error) {
			if input.WithDecryption != nil {
				capturedDecryption = *input.WithDecryption
			}
			return paramOutput(aws.ToString(input.Name), "decrypted"), nil
		},
	}
	c := hotssm.New(mock)

	if _, err := c.GetSecure(context.Background(), "/my/secret"); err != nil {
		t.Fatalf(unexpectedErr, err)
	}
	if !capturedDecryption {
		t.Error("expected WithDecryption=true, got false")
	}
}

func TestGetDoesNotSendDecryption(t *testing.T) {
	var capturedDecryption bool
	mock := &mockSSMClient{
		getParameterFunc: func(_ context.Context, input *ssm.GetParameterInput) (*ssm.GetParameterOutput, error) {
			if input.WithDecryption != nil {
				capturedDecryption = *input.WithDecryption
			}
			return paramOutput(aws.ToString(input.Name), "plain"), nil
		},
	}
	c := hotssm.New(mock)

	if _, err := c.Get(context.Background(), testParam); err != nil {
		t.Fatalf(unexpectedErr, err)
	}
	if capturedDecryption {
		t.Error("expected WithDecryption=false, got true")
	}
}

func TestPrefetchLoadsIntoCache(t *testing.T) {
	mock := &mockSSMClient{
		getParametersFunc: func(_ context.Context, _ *ssm.GetParametersInput) (*ssm.GetParametersOutput, error) {
			return paramsOutput(map[string]string{"/a": "va", "/b": "vb"}), nil
		},
		getParameterFunc: func(_ context.Context, input *ssm.GetParameterInput) (*ssm.GetParameterOutput, error) {
			t.Error("GetParameter should not be called after Prefetch")
			return nil, nil
		},
	}
	c := hotssm.New(mock)
	ctx := context.Background()

	if err := c.Prefetch(ctx, "/a", "/b"); err != nil {
		t.Fatalf("Prefetch failed: %v", err)
	}

	val, err := c.Get(ctx, "/a")
	if err != nil {
		t.Fatalf("Get failed: %v", err)
	}
	if val != "va" {
		t.Errorf("got %q, want %q", val, "va")
	}
	if mock.getParametersCallCount() != 1 {
		t.Errorf("expected 1 GetParameters call, got %d", mock.getParametersCallCount())
	}
}

func TestPrefetchBatchesOver10Names(t *testing.T) {
	mock := &mockSSMClient{
		getParametersFunc: func(_ context.Context, input *ssm.GetParametersInput) (*ssm.GetParametersOutput, error) {
			out := &ssm.GetParametersOutput{}
			for _, n := range input.Names {
				out.Parameters = append(out.Parameters, ssmtypes.Parameter{
					Name:  aws.String(n),
					Value: aws.String("v"),
				})
			}
			return out, nil
		},
	}
	c := hotssm.New(mock)

	names := make([]string, 15)
	for i := range names {
		names[i] = fmt.Sprintf("/param/%d", i)
	}

	if err := c.Prefetch(context.Background(), names...); err != nil {
		t.Fatalf("Prefetch failed: %v", err)
	}
	if mock.getParametersCallCount() != 2 {
		t.Errorf("expected 2 batched GetParameters calls for 15 names, got %d", mock.getParametersCallCount())
	}
}

func TestPrefetchInvalidParametersReturnsError(t *testing.T) {
	mock := &mockSSMClient{
		getParametersFunc: func(_ context.Context, _ *ssm.GetParametersInput) (*ssm.GetParametersOutput, error) {
			return paramsOutput(map[string]string{"/a": "va"}, "/bad"), nil
		},
	}
	c := hotssm.New(mock)

	err := c.Prefetch(context.Background(), "/a", "/bad")
	if err == nil {
		t.Fatal("expected an error for invalid parameters, got nil")
	}
}

func TestPrefetchSecureSendsWithDecryption(t *testing.T) {
	var capturedDecryption bool
	mock := &mockSSMClient{
		getParametersFunc: func(_ context.Context, input *ssm.GetParametersInput) (*ssm.GetParametersOutput, error) {
			if input.WithDecryption != nil {
				capturedDecryption = *input.WithDecryption
			}
			return paramsOutput(map[string]string{"/s": "decrypted"}), nil
		},
	}
	c := hotssm.New(mock)

	if err := c.PrefetchSecure(context.Background(), "/s"); err != nil {
		t.Fatalf("PrefetchSecure failed: %v", err)
	}
	if !capturedDecryption {
		t.Error("expected WithDecryption=true for PrefetchSecure")
	}
}

func TestPrefetchEmptyNamesNoSSMCall(t *testing.T) {
	mock := &mockSSMClient{}
	c := hotssm.New(mock)

	if err := c.Prefetch(context.Background()); err != nil {
		t.Fatalf(unexpectedErr, err)
	}
	if mock.getParametersCallCount() != 0 {
		t.Error("expected no SSM calls for empty Prefetch")
	}
}

func TestInvalidateForcesRefetch(t *testing.T) {
	callCount := 0
	mock := &mockSSMClient{
		getParameterFunc: func(_ context.Context, input *ssm.GetParameterInput) (*ssm.GetParameterOutput, error) {
			callCount++
			return paramOutput(aws.ToString(input.Name), "value"), nil
		},
	}
	c := hotssm.New(mock)
	ctx := context.Background()

	if _, err := c.Get(ctx, testParam); err != nil { // populate cache
		t.Fatalf(unexpectedErr, err)
	}
	c.Invalidate(testParam) // evict
	if _, err := c.Get(ctx, testParam); err != nil { // should re-fetch
		t.Fatalf(unexpectedErr, err)
	}

	if callCount != 2 {
		t.Errorf("expected 2 SSM calls after invalidation, got %d", callCount)
	}
}

func TestInvalidateAllClearsCache(t *testing.T) {
	callCount := 0
	mock := &mockSSMClient{
		getParameterFunc: func(_ context.Context, input *ssm.GetParameterInput) (*ssm.GetParameterOutput, error) {
			callCount++
			return paramOutput(aws.ToString(input.Name), "value"), nil
		},
	}
	c := hotssm.New(mock)
	ctx := context.Background()

	if _, err := c.Get(ctx, "/a"); err != nil {
		t.Fatalf(unexpectedErr, err)
	}
	if _, err := c.Get(ctx, "/b"); err != nil {
		t.Fatalf(unexpectedErr, err)
	}
	c.InvalidateAll()
	if _, err := c.Get(ctx, "/a"); err != nil {
		t.Fatalf(unexpectedErr, err)
	}
	if _, err := c.Get(ctx, "/b"); err != nil {
		t.Fatalf(unexpectedErr, err)
	}

	if callCount != 4 {
		t.Errorf("expected 4 SSM calls after InvalidateAll, got %d", callCount)
	}
}

func TestTTLZeroNeverExpires(t *testing.T) {
	callCount := 0
	mock := &mockSSMClient{
		getParameterFunc: func(_ context.Context, input *ssm.GetParameterInput) (*ssm.GetParameterOutput, error) {
			callCount++
			return paramOutput(aws.ToString(input.Name), "value"), nil
		},
	}
	c := hotssm.New(mock, 0)
	ctx := context.Background()

	if _, err := c.Get(ctx, testParam); err != nil {
		t.Fatalf(unexpectedErr, err)
	}
	time.Sleep(5 * time.Millisecond) // small delay; with TTL=0 should not re-fetch
	if _, err := c.Get(ctx, testParam); err != nil {
		t.Fatalf(unexpectedErr, err)
	}

	if callCount != 1 {
		t.Errorf("expected 1 SSM call with TTL=0 (no expiry), got %d", callCount)
	}
}

func TestGetConcurrentAccess(t *testing.T) {
	mock := &mockSSMClient{
		getParameterFunc: func(_ context.Context, input *ssm.GetParameterInput) (*ssm.GetParameterOutput, error) {
			return paramOutput(aws.ToString(input.Name), "value"), nil
		},
	}
	c := hotssm.New(mock)
	ctx := context.Background()

	const goroutines = 50
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			if _, err := c.Get(ctx, testParam); err != nil {
				t.Errorf("concurrent Get failed: %v", err)
			}
		}()
	}
	wg.Wait()
}
