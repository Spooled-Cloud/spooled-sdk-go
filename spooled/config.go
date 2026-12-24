// Package spooled provides the official Go SDK for Spooled Cloud.
package spooled

import (
	"crypto/tls"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	googlegrpc "google.golang.org/grpc"

	"github.com/spooled-cloud/spooled-sdk-go/internal/version"
)

// Default configuration values
const (
	DefaultBaseURL     = "https://api.spooled.cloud"
	DefaultWSURL       = "wss://api.spooled.cloud"
	DefaultGRPCAddress = "grpc.spooled.cloud:443"
	DefaultTimeout     = 30 * time.Second
	DefaultAPIVersion  = "v1"
	DefaultAPIBasePath = "/api/v1"
)

// Environment variables NewClient reads when the matching option is not set.
const (
	// EnvAPIKey is read when neither WithAPIKey nor WithAccessToken is given.
	EnvAPIKey = "SPOOLED_API_KEY" // #nosec G101 -- an environment variable name, not a credential
	// EnvBaseURL is read when WithBaseURL is not given.
	EnvBaseURL = "SPOOLED_BASE_URL"
	// EnvGRPCAddress is read when WithGRPCAddress is not given.
	EnvGRPCAddress = "SPOOLED_GRPC_ADDRESS"
)

// RetryConfig configures retry behavior for failed requests.
//
// WithRetry replaces the whole default. A field left out is not the default but
// its zero value: no retries (MaxRetries) and no Jitter. Change a copy instead:
//
//	retry := spooled.DefaultRetryConfig()
//	retry.MaxRetries = 5
//	client, err := spooled.NewClient(spooled.WithRetry(retry))
type RetryConfig struct {
	// MaxRetries is the maximum number of retry attempts. 0 or less means none.
	MaxRetries int
	// BaseDelay is the initial delay before the first retry.
	BaseDelay time.Duration
	// MaxDelay is the maximum delay between retries. A server that asks for a
	// longer one (Retry-After) gets it, as long as all delays of a call together
	// stay under MaxRetries * MaxDelay; otherwise the call ends with the error.
	MaxDelay time.Duration
	// Factor is the exponential backoff multiplier.
	Factor float64
	// Jitter spreads the delays (half to one and a half times, never above
	// MaxDelay), so that many clients do not retry at the same moment.
	Jitter bool
}

// DefaultRetryConfig returns the default retry configuration.
func DefaultRetryConfig() RetryConfig {
	return RetryConfig{
		MaxRetries: 3,
		BaseDelay:  1 * time.Second,
		MaxDelay:   30 * time.Second,
		Factor:     2.0,
		Jitter:     true,
	}
}

// CircuitBreakerConfig configures the circuit breaker. It counts calls that met
// an outage: no connection, no answer in time, 5xx.
//
// WithCircuitBreaker replaces the whole default: without Enabled the breaker is
// off. Change a copy of DefaultCircuitBreakerConfig instead.
type CircuitBreakerConfig struct {
	// Enabled determines if circuit breaker is active.
	Enabled bool
	// FailureThreshold is the number of failures before opening the circuit.
	FailureThreshold int
	// SuccessThreshold is the number of successes needed to close the circuit.
	SuccessThreshold int
	// Timeout is the duration the circuit stays open before allowing a test request.
	Timeout time.Duration
}

// DefaultCircuitBreakerConfig returns the default circuit breaker configuration.
func DefaultCircuitBreakerConfig() CircuitBreakerConfig {
	return CircuitBreakerConfig{
		Enabled:          true,
		FailureThreshold: 5,
		SuccessThreshold: 3,
		Timeout:          30 * time.Second,
	}
}

// GRPCOptions configures the gRPC client returned by Client.GRPC.
type GRPCOptions struct {
	// UseTLS forces TLS on or off. When nil, TLS is used when TLSConfig is set and
	// for port 443 (or an address with no port), and plaintext for every other
	// port, so a local dev server at "localhost:50051" works as is. A TLS endpoint
	// on another port such as "grpc.example.com:8443" needs UseTLS set to true or
	// a TLSConfig: without them the API key is sent there in clear text.
	UseTLS *bool
	// TLSConfig is a custom TLS configuration (root CAs, client certificates...).
	// Setting it turns TLS on, unless UseTLS says otherwise.
	TLSConfig *tls.Config
	// DialOptions are additional gRPC dial options.
	DialOptions []googlegrpc.DialOption
	// Timeout is how long one attempt to connect may take (default: 5s). How long
	// a call may take is set by its context; a unary call without a deadline ends
	// after Config.Timeout.
	Timeout time.Duration
}

// Logger is the interface for debug logging.
type Logger interface {
	Debug(msg string, keysAndValues ...any)
}

// LoggerFunc is a function adapter for Logger.
type LoggerFunc func(msg string, keysAndValues ...any)

// Debug implements Logger.
func (f LoggerFunc) Debug(msg string, keysAndValues ...any) {
	f(msg, keysAndValues...)
}

// Config holds the SDK configuration.
type Config struct {
	// APIKey is the API key for authentication (keys start with sp_live_ or sp_test_).
	APIKey string
	// AccessToken is a JWT access token (alternative to API key).
	AccessToken string
	// RefreshToken is a JWT refresh token for automatic token renewal.
	RefreshToken string
	// AdminKey is the admin API key (for /api/v1/admin/* endpoints; uses X-Admin-Key header).
	AdminKey string

	// BaseURL is the base URL for the REST API.
	BaseURL string
	// WSURL is the WebSocket URL for realtime events.
	WSURL string
	// GRPCAddress is the gRPC server address. It is empty when BaseURL is not
	// Spooled Cloud and no address was given; see Client.GRPC.
	GRPCAddress string
	// GRPC holds the TLS and dial options for the gRPC client (Client.GRPC).
	GRPC GRPCOptions

	// Timeout is the request timeout.
	Timeout time.Duration
	// Retry is the retry configuration.
	Retry RetryConfig
	// CircuitBreaker is the circuit breaker configuration.
	CircuitBreaker CircuitBreakerConfig

	// Headers are additional headers to include in all requests.
	Headers map[string]string
	// UserAgent is the custom user agent string.
	UserAgent string
	// Logger is the debug logger.
	Logger Logger
	// AutoRefreshToken enables automatic token refresh.
	AutoRefreshToken bool
}

// Option is a functional option for configuring the client.
type Option func(*Config)

// WithAPIKey sets the API key for authentication.
func WithAPIKey(key string) Option {
	return func(c *Config) {
		c.APIKey = key
	}
}

// WithAccessToken sets the JWT access token.
func WithAccessToken(token string) Option {
	return func(c *Config) {
		c.AccessToken = token
	}
}

// WithRefreshToken sets the JWT refresh token.
func WithRefreshToken(token string) Option {
	return func(c *Config) {
		c.RefreshToken = token
	}
}

// WithAdminKey sets the admin API key.
func WithAdminKey(key string) Option {
	return func(c *Config) {
		c.AdminKey = key
	}
}

// WithBaseURL sets the base URL for the REST API. For a server of your own set
// WithGRPCAddress too if you use Client.GRPC; the realtime URL follows the base
// URL unless WithWSURL is given.
func WithBaseURL(url string) Option {
	return func(c *Config) {
		c.BaseURL = strings.TrimSuffix(url, "/")
	}
}

// WithWSURL sets the WebSocket URL.
func WithWSURL(url string) Option {
	return func(c *Config) {
		c.WSURL = strings.TrimSuffix(url, "/")
	}
}

// WithGRPCAddress sets the gRPC server address.
func WithGRPCAddress(addr string) Option {
	return func(c *Config) {
		c.GRPCAddress = addr
	}
}

// WithGRPCOptions sets the TLS and dial options of the gRPC client.
func WithGRPCOptions(opts GRPCOptions) Option {
	return func(c *Config) {
		c.GRPC = opts
	}
}

// WithGRPCTLS forces TLS on or off for the gRPC client, overriding the
// port-based default.
func WithGRPCTLS(enabled bool) Option {
	return func(c *Config) {
		c.GRPC.UseTLS = &enabled
	}
}

// WithTimeout sets the request timeout.
func WithTimeout(d time.Duration) Option {
	return func(c *Config) {
		c.Timeout = d
	}
}

// WithRetry sets the retry configuration.
func WithRetry(cfg RetryConfig) Option {
	return func(c *Config) {
		c.Retry = cfg
	}
}

// WithCircuitBreaker sets the circuit breaker configuration.
func WithCircuitBreaker(cfg CircuitBreakerConfig) Option {
	return func(c *Config) {
		c.CircuitBreaker = cfg
	}
}

// WithHeaders sets additional headers for all requests.
func WithHeaders(headers map[string]string) Option {
	return func(c *Config) {
		if c.Headers == nil {
			c.Headers = make(map[string]string)
		}
		for k, v := range headers {
			c.Headers[k] = v
		}
	}
}

// WithUserAgent sets a custom user agent string.
func WithUserAgent(ua string) Option {
	return func(c *Config) {
		c.UserAgent = ua
	}
}

// WithLogger sets the debug logger.
func WithLogger(l Logger) Option {
	return func(c *Config) {
		c.Logger = l
	}
}

// WithDebug enables debug logging to stdout.
func WithDebug(enabled bool) Option {
	return func(c *Config) {
		if enabled {
			c.Logger = LoggerFunc(func(msg string, keysAndValues ...any) {
				// Simple debug output with key-value pairs
				parts := []any{"[spooled-sdk]", msg}
				for i := 0; i < len(keysAndValues); i += 2 {
					if i+1 < len(keysAndValues) {
						parts = append(parts, fmt.Sprintf("%v=%v", keysAndValues[i], keysAndValues[i+1]))
					}
				}
				fmt.Println(parts...)
			})
		}
	}
}

// WithAutoRefreshToken enables or disables automatic token refresh.
func WithAutoRefreshToken(enabled bool) Option {
	return func(c *Config) {
		c.AutoRefreshToken = enabled
	}
}

// newDefaultConfig creates a new config with default values.
func newDefaultConfig() *Config {
	return &Config{
		BaseURL:          DefaultBaseURL,
		WSURL:            DefaultWSURL,
		Timeout:          DefaultTimeout,
		Retry:            DefaultRetryConfig(),
		CircuitBreaker:   DefaultCircuitBreakerConfig(),
		Headers:          make(map[string]string),
		UserAgent:        version.UserAgent(),
		AutoRefreshToken: true,
	}
}

// resolveConfig applies the environment, then options, and resolves derived
// values. Options win over the environment: SPOOLED_BASE_URL and
// SPOOLED_GRPC_ADDRESS are applied before the options, and SPOOLED_API_KEY is
// used only when no option supplied an API key or an access token. An empty
// WithAPIKey or WithAccessToken (after trimming) counts as unset, so
// WithAPIKey("") still falls back to SPOOLED_API_KEY.
func resolveConfig(opts ...Option) *Config {
	cfg := newDefaultConfig()
	if baseURL := strings.TrimSpace(os.Getenv(EnvBaseURL)); baseURL != "" {
		cfg.BaseURL = strings.TrimSuffix(baseURL, "/")
	}
	if addr := strings.TrimSpace(os.Getenv(EnvGRPCAddress)); addr != "" {
		cfg.GRPCAddress = addr
	}
	for _, opt := range opts {
		opt(cfg)
	}

	// Trim whitespace (including a trailing newline) from every credential.
	// Go's net/http and the tonic-based gRPC gateway both reject CR/LF in
	// header values with an opaque error; users who read keys from files or
	// paste them into shells routinely end up with a stray '\n', so we
	// normalize here rather than surfacing an inscrutable transport failure.
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	cfg.AccessToken = strings.TrimSpace(cfg.AccessToken)
	cfg.RefreshToken = strings.TrimSpace(cfg.RefreshToken)
	cfg.AdminKey = strings.TrimSpace(cfg.AdminKey)

	if cfg.APIKey == "" && cfg.AccessToken == "" {
		cfg.APIKey = strings.TrimSpace(os.Getenv(EnvAPIKey))
	}

	// The default gRPC address goes with the default base URL. With any other one
	// it would hand the key of that server to Spooled Cloud.
	if cfg.GRPCAddress == "" && isSpooledCloud(cfg.BaseURL) {
		cfg.GRPCAddress = DefaultGRPCAddress
	}

	// Derive WS URL from base URL if not explicitly set
	if cfg.WSURL == DefaultWSURL && cfg.BaseURL != DefaultBaseURL {
		cfg.WSURL = deriveWSURL(cfg.BaseURL)
	}

	return cfg
}

func isSpooledCloud(baseURL string) bool {
	u, err := url.Parse(baseURL)
	return err == nil && (u.Hostname() == "spooled.cloud" || strings.HasSuffix(u.Hostname(), ".spooled.cloud"))
}

// deriveWSURL converts an HTTP URL to a WebSocket URL.
func deriveWSURL(baseURL string) string {
	if strings.HasPrefix(baseURL, "https://") {
		return "wss://" + strings.TrimPrefix(baseURL, "https://")
	}
	if strings.HasPrefix(baseURL, "http://") {
		return "ws://" + strings.TrimPrefix(baseURL, "http://")
	}
	return baseURL
}
