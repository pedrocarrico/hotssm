# hotssm

[![CI](https://github.com/pedrocarrico/hotssm/actions/workflows/ci.yml/badge.svg)](https://github.com/pedrocarrico/hotssm/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/pedrocarrico/hotssm.svg)](https://pkg.go.dev/github.com/pedrocarrico/hotssm)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)

A thread-safe, TTL-based in-memory cache for [AWS SSM Parameter Store](https://docs.aws.amazon.com/systems-manager/latest/userguide/systems-manager-parameter-store.html) values, designed for AWS Lambda functions.

Lambda containers are reused across invocations (warm starts). Without caching, every invocation that reads a parameter makes a live SSM API call — adding latency and cost.
`hotssm` fetches each parameter once and serves it from memory, re-fetching only after the TTL expires.

## Installation

```sh
go get github.com/pedrocarrico/hotssm
```

## Usage

### Creating a cache

```go
import (
    "github.com/aws/aws-sdk-go-v2/config"
    "github.com/aws/aws-sdk-go-v2/service/ssm"
    "github.com/pedrocarrico/hotssm"
)

cfg, err := config.LoadDefaultConfig(ctx)
if err != nil {
    log.Fatal(err)
}

// Omit the TTL to use the built-in 5-minute default.
cache := hotssm.New(ssm.NewFromConfig(cfg))

// Re-fetch parameters after 10 minutes.
cache := hotssm.New(ssm.NewFromConfig(cfg), 10*time.Minute)

// Cache for the entire lifetime of the Lambda container (never re-fetch).
cache := hotssm.New(ssm.NewFromConfig(cfg), 0)
```

### Fetching parameters

```go
// String parameter
dbURL, err := cache.Get(ctx, "/myapp/prod/db-url")

// SecureString parameter (KMS-decrypted)
apiKey, err := cache.GetSecure(ctx, "/myapp/prod/api-key")
```

On the first call the value is fetched from AWS SSM Parameter Store and stored in the cache. Subsequent calls within the TTL window return the cached value without any new network request.

### Batch pre-loading (recommended for cold starts)

Load all parameters your function needs in one shot during the Lambda init phase, before the handler runs. This replaces multiple serial SSM round-trips with a single batched call (or a small number of batched calls if you have more than 10 parameters).

```go
// String parameters
err := cache.Prefetch(ctx,
    "/myapp/prod/db-url",
    "/myapp/prod/region",
)

// SecureString parameters (KMS-decrypted)
err := cache.PrefetchSecure(ctx,
    "/myapp/prod/api-key",
    "/myapp/prod/jwt-secret",
)
```

`Prefetch` and `PrefetchSecure` automatically batch requests into groups of 10, which is the SSM `GetParameters` API limit.

### Cache invalidation

```go
// Evict specific entries — next Get/GetSecure will re-fetch from SSM.
cache.Invalidate("/myapp/prod/api-key")

// Clear the entire cache.
cache.InvalidateAll()
```

## AWS Lambda example

The recommended pattern is to initialise `hotssm` and pre-load all required parameters **outside the handler**, in the Lambda init phase. This runs once per container and is shared across all warm invocations.

```go
package main

import (
    "context"
    "database/sql"
    "log"
    "time"

    "github.com/aws/aws-lambda-go/lambda"
    "github.com/aws/aws-sdk-go-v2/config"
    "github.com/aws/aws-sdk-go-v2/service/ssm"
    _ "github.com/lib/pq"
    "github.com/pedrocarrico/hotssm"
)

// params is populated once during the Lambda init phase.
var params *hotssm.SSMCache

func init() {
    ctx := context.Background()

    cfg, err := config.LoadDefaultConfig(ctx)
    if err != nil {
        log.Fatalf("load AWS config: %v", err)
    }

    // Cache parameters for 5 minutes (default). Pass 0 as the second argument
    // to cache for the entire lifetime of the container without re-fetching.
    params = hotssm.New(ssm.NewFromConfig(cfg))

    // Pre-load all parameters the function needs. This runs once per cold
    // start; warm invocations read from memory.
    if err := params.Prefetch(ctx, "/myapp/prod/db-host", "/myapp/prod/db-name"); err != nil {
        log.Fatalf("prefetch SSM params: %v", err)
    }
    if err := params.PrefetchSecure(ctx, "/myapp/prod/db-password"); err != nil {
        log.Fatalf("prefetch secure SSM params: %v", err)
    }
}

type Event struct {
    UserID string `json:"user_id"`
}

type Response struct {
    Message string `json:"message"`
}

func handler(ctx context.Context, event Event) (Response, error) {
    // All three reads are served from the in-memory cache — no SSM calls.
    dbHost, err := params.Get(ctx, "/myapp/prod/db-host")
    if err != nil {
        return Response{}, err
    }
    dbName, err := params.Get(ctx, "/myapp/prod/db-name")
    if err != nil {
        return Response{}, err
    }
    dbPassword, err := params.GetSecure(ctx, "/myapp/prod/db-password")
    if err != nil {
        return Response{}, err
    }

    dsn := "host=" + dbHost + " dbname=" + dbName + " password=" + dbPassword + " sslmode=require"
    db, err := sql.Open("postgres", dsn)
    if err != nil {
        return Response{}, err
    }
    defer db.Close()

    // ... query the database ...
    _ = db
    return Response{Message: "ok"}, nil
}

func main() {
    lambda.Start(handler)
}
```

### Required IAM permissions

The Lambda execution role must be allowed to read the parameters it uses:

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Action": [
        "ssm:GetParameter",
        "ssm:GetParameters"
      ],
      "Resource": "arn:aws:ssm:us-east-1:123456789012:parameter/myapp/prod/*"
    },
    {
      "Effect": "Allow",
      "Action": "kms:Decrypt",
      "Resource": "arn:aws:kms:us-east-1:123456789012:key/<your-kms-key-id>"
    }
  ]
}
```

The `kms:Decrypt` permission is only required when reading `SecureString` parameters.

## API reference

| Symbol | Description |
|---|---|
| `New(SSMClient, ttl ...time.Duration) *SSMCache` | Create a new cache; omit `ttl` for the 5-minute default, or pass `0` to never expire |
| `(*SSMCache).Get(ctx, name) (string, error)` | Get a `String` parameter |
| `(*SSMCache).GetSecure(ctx, name) (string, error)` | Get a `SecureString` parameter with KMS decryption |
| `(*SSMCache).Prefetch(ctx, names...) error` | Batch-load `String` parameters into the cache |
| `(*SSMCache).PrefetchSecure(ctx, names...) error` | Batch-load `SecureString` parameters into the cache |
| `(*SSMCache).Invalidate(names...)` | Evict specific entries from the cache |
| `(*SSMCache).InvalidateAll()` | Clear the entire cache |

`SSMClient` is an interface, so you can inject a mock in tests without hitting AWS.

## Contributing

Contributions are welcome. Please follow these steps:

1. Fork the repository and create a feature branch from `main`.
2. Write tests for any new behaviour and run the suite with the race detector before opening a PR:
   ```sh
   go test ./... -race
   ```
3. Keep commits focused and write clear commit messages.
4. Open a pull request describing what the change does and why.

Bug reports and feature requests are also welcome via [GitHub Issues](https://github.com/pedrocarrico/hotssm/issues).

## License

MIT
