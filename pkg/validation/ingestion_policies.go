package validation

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/middleware"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/twmb/franz-go/pkg/kgo"
	"golang.org/x/time/rate"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"github.com/grafana/loki/v3/pkg/distributor/shardstreams"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/util/flagext"
	"github.com/grafana/loki/v3/pkg/util/grpcmeta"
)

const (
	GlobalPolicy = "*"

	HTTPHeaderIngestionPolicyKey   = "X-Loki-Ingestion-Policy"
	lowerIngestionPolicyHeaderName = "x-loki-ingestion-policy"

	// MinLimitsServiceStreamsExpiry is the shortest
	// limits_service_streams_expiry allowed. Limits service instances can see
	// a live stream's last push minutes late: the frontend caches accepted
	// streams, and other zones only see the stream through metadata records
	// for past rate buckets. A shorter expiry could evict streams that are
	// still live.
	MinLimitsServiceStreamsExpiry = 5 * time.Minute
)

type PriorityStream struct {
	Priority int               `yaml:"priority" json:"priority" doc:"description=The bigger the value, the higher the priority."`
	Selector string            `yaml:"selector" json:"selector" doc:"description=Stream selector expression."`
	Matchers []*labels.Matcher `yaml:"-" json:"-"` // populated during validation.
}

func (p *PriorityStream) Matches(lbs labels.Labels) bool {
	for _, m := range p.Matchers {
		if !m.Matches(lbs.Get(m.Name)) {
			return false
		}
	}
	return true
}

type PolicyStreamMapping map[string][]*PriorityStream

func (p *PolicyStreamMapping) Validate() error {
	for policyName, policyStreams := range *p {
		for idx, policyStream := range policyStreams {
			matchers, err := syntax.ParseMatchers(policyStream.Selector, true)
			if err != nil {
				return fmt.Errorf("invalid labels matchers for policy stream mapping: %w", err)
			}
			(*p)[policyName][idx].Matchers = matchers
		}

		// Sort the mappings by priority. Higher priority mappings come first.
		slices.SortFunc(policyStreams, func(a, b *PriorityStream) int {
			return b.Priority - a.Priority
		})
	}

	return nil
}

// PolicyFor returns all the policies that matches the given labels with the highest priority.
// Note that this method will return multiple policies if two different policies match the same labels
// with the same priority.
// Returned policies are sorted alphabetically.
// If no policies match, it returns an empty slice.
// If a policy is set via the X-Loki-Ingestion-Policy header (passed through context), it overrides
// all stream-to-policy mappings and returns that policy.
func (p *PolicyStreamMapping) PolicyFor(ctx context.Context, lbs labels.Labels) []string {
	// Check if a policy was set via the HTTP header (X-Loki-Ingestion-Policy)
	// This overrides any stream-to-policy mappings
	if headerPolicy := ExtractIngestionPolicyContext(ctx); headerPolicy != "" {
		return []string{headerPolicy}
	}

	var (
		found           bool
		highestPriority int
		matchedPolicies = make(map[string]int, len(*p))
	)

	for policyName, policyStreams := range *p {
		for _, policyStream := range policyStreams {
			// Mappings are sorted by priority (see PolicyStreamMapping.Validate at this file).
			// So we can break early if the current policy has a lower priority than the highest priority matched policy.
			if found && policyStream.Priority < highestPriority {
				break
			}

			if !policyStream.Matches(lbs) {
				continue
			}

			found = true
			highestPriority = policyStream.Priority
			matchedPolicies[policyName] = policyStream.Priority
		}
	}

	// Stick with only the highest priority policies.
	policies := make([]string, 0, len(matchedPolicies))
	for policyName, priority := range matchedPolicies {
		if priority == highestPriority {
			policies = append(policies, policyName)
		}
	}

	// Sort the policies alphabetically.
	slices.Sort(policies)

	return policies
}

// ApplyDefaultPolicyStreamMappings applies default policy stream mappings to the current mapping.
// The defaults are merged with the existing mappings, with existing mappings taking precedence.
func (p *PolicyStreamMapping) ApplyDefaultPolicyStreamMappings(defaults PolicyStreamMapping) error {
	if defaults == nil {
		return nil
	}

	// If the current mapping is nil, initialize it
	if *p == nil {
		*p = make(PolicyStreamMapping)
	}

	// Merge defaults with existing mappings
	for policyName, defaultStreams := range defaults {
		if existingStreams, exists := (*p)[policyName]; exists {
			// If the policy already exists, merge the streams
			// We need to check for duplicates based on selector to avoid adding the same stream twice
			existingSelectors := make(map[string]bool)
			for _, stream := range existingStreams {
				existingSelectors[stream.Selector] = true
			}

			// Add default streams that don't already exist
			for _, defaultStream := range defaultStreams {
				if !existingSelectors[defaultStream.Selector] {
					existingStreams = append(existingStreams, defaultStream)
				}
			}
			(*p)[policyName] = existingStreams
		} else {
			// If the policy doesn't exist, copy all default streams
			streamsCopy := make([]*PriorityStream, len(defaultStreams))
			for i, stream := range defaultStreams {
				streamsCopy[i] = &PriorityStream{
					Priority: stream.Priority,
					Selector: stream.Selector,
					Matchers: stream.Matchers,
				}
			}
			(*p)[policyName] = streamsCopy
		}
	}

	// Re-validate after merging to ensure proper sorting. The defaults are already validated
	// so this should not fail, but playing it safe here and returning the error.
	if err := p.Validate(); err != nil {
		return fmt.Errorf("validation failed after merging with the defaults: %w", err)
	}
	return nil
}

// policyContextKey is used as a key for context values to avoid collisions
type policyContextKey int

const (
	ingestionPolicyContextKey policyContextKey = 1
)

// ExtractIngestionPolicyHTTP retrieves the ingestion policy from the HTTP header and returns it.
// If no policy is found, it returns an empty string.
func ExtractIngestionPolicyHTTP(r *http.Request) string {
	return r.Header.Get(HTTPHeaderIngestionPolicyKey)
}

// InjectIngestionPolicyContext returns a derived context containing the provided ingestion policy.
func InjectIngestionPolicyContext(ctx context.Context, policy string) context.Context {
	return context.WithValue(ctx, ingestionPolicyContextKey, policy)
}

// ExtractIngestionPolicyContext gets the embedded ingestion policy from the context.
// If no policy is found, it returns an empty string.
func ExtractIngestionPolicyContext(ctx context.Context) string {
	policy, ok := ctx.Value(ingestionPolicyContextKey).(string)
	if !ok {
		return ""
	}
	return policy
}

type ingestionPolicyMiddleware struct {
	logger log.Logger
}

// NewIngestionPolicyMiddleware creates a middleware that extracts the ingestion policy
// from the HTTP header and injects it into the context of the request.
func NewIngestionPolicyMiddleware(logger log.Logger) middleware.Interface {
	return &ingestionPolicyMiddleware{
		logger: logger,
	}
}

// Wrap implements the middleware interface
func (m *ingestionPolicyMiddleware) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if policy := ExtractIngestionPolicyHTTP(r); policy != "" {
			r = r.Clone(InjectIngestionPolicyContext(r.Context(), policy))
		}

		next.ServeHTTP(w, r)
	})
}

// gRPC interceptor functions for propagating ingestion policy from distributor to ingester

func injectIntoGRPCRequest(ctx context.Context) (context.Context, error) {
	policy := ExtractIngestionPolicyContext(ctx)
	if policy == "" {
		return ctx, nil
	}

	return grpcmeta.SetOutgoing(ctx, lowerIngestionPolicyHeaderName, policy), nil
}

// ClientIngestionPolicyInterceptor is a gRPC unary client interceptor that propagates the ingestion policy
func ClientIngestionPolicyInterceptor(ctx context.Context, method string, req, reply interface{}, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	ctx, err := injectIntoGRPCRequest(ctx)
	if err != nil {
		return err
	}

	return invoker(ctx, method, req, reply, cc, opts...)
}

// StreamClientIngestionPolicyInterceptor is a gRPC stream client interceptor that propagates the ingestion policy
func StreamClientIngestionPolicyInterceptor(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	ctx, err := injectIntoGRPCRequest(ctx)
	if err != nil {
		return nil, err
	}

	return streamer(ctx, desc, cc, method, opts...)
}

func extractFromGRPCRequest(ctx context.Context) (context.Context, error) {
	headerValues := metadata.ValueFromIncomingContext(ctx, lowerIngestionPolicyHeaderName)
	if len(headerValues) == 0 {
		return ctx, nil
	}

	// Pick first header value
	policy := headerValues[0]
	if policy == "" {
		return ctx, nil
	}

	return InjectIngestionPolicyContext(ctx, policy), nil
}

// ServerIngestionPolicyInterceptor is a gRPC unary server interceptor that extracts the ingestion policy
func ServerIngestionPolicyInterceptor(ctx context.Context, req interface{}, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
	ctx, err := extractFromGRPCRequest(ctx)
	if err != nil {
		return nil, err
	}

	return handler(ctx, req)
}

// StreamServerIngestionPolicyInterceptor is a gRPC stream server interceptor that extracts the ingestion policy
func StreamServerIngestionPolicyInterceptor(srv interface{}, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	ctx, err := extractFromGRPCRequest(ss.Context())
	if err != nil {
		return err
	}

	return handler(srv, serverStream{
		ctx:          ctx,
		ServerStream: ss,
	})
}

type serverStream struct {
	ctx context.Context
	grpc.ServerStream
}

func (ss serverStream) Context() context.Context {
	return ss.ctx
}

// IngestionPoliciesKafkaProducerInterceptor extracts the ingestion policy from context and adds it as a record header to all records
func IngestionPoliciesKafkaProducerInterceptor(ctx context.Context, records []*kgo.Record) error {
	// Check once if policy exists to avoid looping if not needed
	policy := ExtractIngestionPolicyContext(ctx)
	if policy == "" {
		return nil
	}

	// Add header to all records
	header := kgo.RecordHeader{
		Key:   lowerIngestionPolicyHeaderName,
		Value: []byte(policy),
	}
	for _, record := range records {
		record.Headers = append(record.Headers, header)
	}
	return nil
}

// IngestionPoliciesKafkaHeadersToContext extracts the ingestion policy from record headers and injects it into context
func IngestionPoliciesKafkaHeadersToContext(ctx context.Context, headers []kgo.RecordHeader) context.Context {
	for _, header := range headers {
		if header.Key == lowerIngestionPolicyHeaderName {
			return InjectIngestionPolicyContext(ctx, string(header.Value))
		}
	}
	return ctx
}

// PerPolicyConfigOverride holds optional per-policy overrides for the stream-sharding Config.
// Each field is a pointer so that a nil field inherits the value from the base (tenant) Config —
// this lets a policy change just one setting (e.g. toggle time sharding) without restating the rest.
type PerPolicyConfigOverride struct {
	Enabled                  *bool             `yaml:"enabled" json:"enabled" doc:"description=Override shard_streams.enabled for a specific policy."`
	DesiredRate              *flagext.ByteSize `yaml:"desired_rate" json:"desired_rate" doc:"description=Override shard_streams.desired_rate for a specific policy."`
	TimeShardingEnabled      *bool             `yaml:"time_sharding_enabled" json:"time_sharding_enabled" doc:"description=Override shard_streams.time_sharding_enabled for a specific policy."`
	TimeShardingIgnoreRecent *model.Duration   `yaml:"time_sharding_ignore_recent" json:"time_sharding_ignore_recent" doc:"description=Override shard_streams.time_sharding_ignore_recent for a specific policy."`
	LoggingEnabled           *bool             `yaml:"logging_enabled" json:"logging_enabled" doc:"description=Override shard_streams.logging_enabled for a specific policy."`
}

// ApplyTo returns base with only the override's non-nil fields replaced. A nil override (or one
// with all-nil fields) returns base unchanged.
func (o *PerPolicyConfigOverride) ApplyTo(base shardstreams.Config) shardstreams.Config {
	if o == nil {
		return base
	}
	if o.Enabled != nil {
		base.Enabled = *o.Enabled
	}
	if o.DesiredRate != nil {
		base.DesiredRate = *o.DesiredRate
	}
	if o.TimeShardingEnabled != nil {
		base.TimeShardingEnabled = *o.TimeShardingEnabled
	}
	if o.TimeShardingIgnoreRecent != nil {
		base.TimeShardingIgnoreRecent = time.Duration(*o.TimeShardingIgnoreRecent)
	}
	if o.LoggingEnabled != nil {
		base.LoggingEnabled = *o.LoggingEnabled
	}
	return base
}

// PolicyOverridableLimits holds the per-policy overrides for a single policy. Every limit field is
// a pointer: a nil field means "not overridden" (the tenant value is inherited and usage counts
// against the shared tenant bucket); a non-nil field overrides the tenant value for streams
// resolved to the policy. InheritLimits changes what a nil field means: the tenant value is still
// used, but it is reported as overridden, so usage is tracked in a policy-specific bucket.
type PolicyOverridableLimits struct {
	MaxLocalStreamsPerUser  *int                     `yaml:"max_streams_per_user" json:"max_streams_per_user" doc:"hidden"`
	MaxGlobalStreamsPerUser *int                     `yaml:"max_global_streams_per_user" json:"max_global_streams_per_user" doc:"hidden"`
	IngestionRateMB         *float64                 `yaml:"ingestion_rate_mb" json:"ingestion_rate_mb" doc:"hidden"`
	IngestionBurstSizeMB    *float64                 `yaml:"ingestion_burst_size_mb" json:"ingestion_burst_size_mb" doc:"hidden"`
	PerStreamRateLimit      *flagext.ByteSize        `yaml:"per_stream_rate_limit" json:"per_stream_rate_limit" doc:"hidden"`
	PerStreamRateLimitBurst *flagext.ByteSize        `yaml:"per_stream_rate_limit_burst" json:"per_stream_rate_limit_burst" doc:"hidden"`
	ShardStreams            *PerPolicyConfigOverride `yaml:"shard_streams" json:"shard_streams" doc:"hidden"`

	// LimitsServiceStreamsExpiry makes the limits service evict the
	// policy's streams once idle for this long. 0 disables it; otherwise it
	// must be at least MinLimitsServiceStreamsExpiry. Requires
	// max_global_streams_per_user or inherit_limits.
	LimitsServiceStreamsExpiry *model.Duration `yaml:"limits_service_streams_expiry" json:"limits_service_streams_expiry" doc:"hidden"`

	// RejectPartialWrites is for rejecting the whole push with a 429 if
	// any of its streams is rejected with a 429. It applies to any push
	// containing at least one stream resolved to the policy. It is not
	// affected by inherit_limits.
	RejectPartialWrites bool `yaml:"reject_partial_writes" json:"reject_partial_writes" doc:"hidden"`

	// ChunkIdlePeriod overrides -ingester.chunks-idle-period for the policy's streams.
	// Unset or 0 keeps -ingester.chunks-idle-period.
	// Note: a very short period may flush too-small chunks.
	// It is not affected by inherit_limits.
	ChunkIdlePeriod *model.Duration `yaml:"chunk_idle_period" json:"chunk_idle_period" doc:"hidden"`

	// ShedBelowAvailableBurst makes the policy sheddable: when its streams do not fit the ingestion
	// rate limit, only they are discarded, and the rest of the push is written and succeeds. The
	// client is not told, so it does not retry them. Streams that share the tenant's bucket are
	// also discarded if admitting them would leave less than this share (0 <= x < 1) of the
	// tenant's burst available, which reserves it for the other streams. The value has no such
	// effect on a policy with its own ingestion rate, which only uses its own bucket.
	// Unset means the policy is not sheddable. It is not affected by inherit_limits.
	ShedBelowAvailableBurst *float64 `yaml:"shed_below_available_burst" json:"shed_below_available_burst" doc:"hidden"`

	// InheritLimits, when true, makes every unset limit field resolve to the tenant-level value
	// while still reporting overridden=true, so the policy gets the same limits as the tenant but
	// tracked in its own bucket. Explicitly set fields take precedence. It applies to
	// max_streams_per_user, max_global_streams_per_user, ingestion_rate_mb,
	// ingestion_burst_size_mb, per_stream_rate_limit and per_stream_rate_limit_burst.
	InheritLimits bool `yaml:"inherit_limits" json:"inherit_limits" doc:"hidden"`
}

// Validate checks that the overridden values are non-negative, and that
// limits_service_streams_expiry is either 0 or a valid expiry for a policy with its own
// stream bucket. Returned errors are field-scoped; callers add the policy
// context.
func (p PolicyOverridableLimits) Validate() error {
	if p.LimitsServiceStreamsExpiry != nil && *p.LimitsServiceStreamsExpiry != 0 {
		if time.Duration(*p.LimitsServiceStreamsExpiry) < MinLimitsServiceStreamsExpiry {
			return fmt.Errorf("limits_service_streams_expiry must be 0 or >= %s", MinLimitsServiceStreamsExpiry)
		}
		if p.MaxGlobalStreamsPerUser == nil && !p.InheritLimits {
			return errors.New("limits_service_streams_expiry requires max_global_streams_per_user or inherit_limits to be set")
		}
	}
	if (p.IngestionRateMB != nil && *p.IngestionRateMB < 0) || (p.IngestionBurstSizeMB != nil && *p.IngestionBurstSizeMB < 0) {
		return errors.New("ingestion_rate_mb and ingestion_burst_size_mb must be >= 0")
	}
	if (p.PerStreamRateLimit != nil && p.PerStreamRateLimit.Val() < 0) || (p.PerStreamRateLimitBurst != nil && p.PerStreamRateLimitBurst.Val() < 0) {
		return errors.New("per_stream_rate_limit and per_stream_rate_limit_burst must be >= 0")
	}
	if p.ShardStreams != nil && p.ShardStreams.DesiredRate != nil && p.ShardStreams.DesiredRate.Val() < 0 {
		return errors.New("shard_streams.desired_rate must be >= 0")
	}
	if p.ChunkIdlePeriod != nil && *p.ChunkIdlePeriod < 0 {
		return errors.New("chunk_idle_period must be >= 0")
	}
	// Written so that NaN is rejected too.
	if p.ShedBelowAvailableBurst != nil && !(*p.ShedBelowAvailableBurst >= 0 && *p.ShedBelowAvailableBurst < 1) {
		return errors.New("shed_below_available_burst must be >= 0 and < 1")
	}
	return nil
}

// IngestionPolicyOverrideLimits exposes the per-policy limit overrides. Each scalar accessor
// returns (value, overridden) where overridden reports whether the policy explicitly set that
// limit (or inherits it via inherit_limits, in which case the tenant value is returned); when
// false the caller should fall back to the tenant-level limit.
type IngestionPolicyOverrideLimits interface {
	PolicyMaxLocalStreamsPerUser(userID, policy string) (int, bool)
	PolicyMaxGlobalStreamsPerUser(userID, policy string) (int, bool)
	PolicyIngestionRateBytes(userID, policy string) (float64, bool)
	PolicyIngestionBurstSizeBytes(userID, policy string) (int, bool)
	PolicyPerStreamRateLimit(userID, policy string) (RateLimit, bool)
	PolicyShardStreams(userID, policy string) (shardstreams.Config, bool)
}

// policyOverride returns the override entry for the given policy, or (zero, false) when the policy
// is empty or has no entry.
func (o *Overrides) policyOverride(userID, policy string) (PolicyOverridableLimits, bool) {
	if policy == "" {
		return PolicyOverridableLimits{}, false
	}
	pl, ok := o.getOverridesForUser(userID).PolicyOverrideLimits[policy]
	return pl, ok
}

func (o *Overrides) PolicyMaxLocalStreamsPerUser(userID, policy string) (int, bool) {
	pl, ok := o.policyOverride(userID, policy)
	if !ok {
		return 0, false
	}
	if pl.MaxLocalStreamsPerUser != nil {
		return *pl.MaxLocalStreamsPerUser, true
	}
	if pl.InheritLimits {
		return o.MaxLocalStreamsPerUser(userID), true
	}
	return 0, false
}

// PolicyLimitsServiceStreamsExpiry returns how long a stream of the policy may go
// unseen before the limits service expires it. It reports false when the
// policy does not set a positive expiry.
func (o *Overrides) PolicyLimitsServiceStreamsExpiry(userID, policy string) (time.Duration, bool) {
	pl, ok := o.policyOverride(userID, policy)
	if !ok || pl.LimitsServiceStreamsExpiry == nil || *pl.LimitsServiceStreamsExpiry <= 0 {
		return 0, false
	}
	return time.Duration(*pl.LimitsServiceStreamsExpiry), true
}

func (o *Overrides) PolicyMaxGlobalStreamsPerUser(userID, policy string) (int, bool) {
	pl, ok := o.policyOverride(userID, policy)
	if !ok {
		return 0, false
	}
	if pl.MaxGlobalStreamsPerUser != nil {
		return *pl.MaxGlobalStreamsPerUser, true
	}
	if pl.InheritLimits {
		return o.MaxGlobalStreamsPerUser(userID), true
	}
	return 0, false
}

func (o *Overrides) PolicyIngestionRateBytes(userID, policy string) (float64, bool) {
	pl, ok := o.policyOverride(userID, policy)
	if !ok {
		return 0, false
	}
	if pl.IngestionRateMB != nil {
		return *pl.IngestionRateMB * bytesInMB, true
	}
	if pl.InheritLimits {
		return o.IngestionRateBytes(userID), true
	}
	return 0, false
}

// PolicyIngestionBurstSizeBytes returns the per-policy ingestion burst and whether it was
// overridden. overridden is true whenever the policy explicitly sets the burst, including an
// explicit 0 (which blocks ingestion); callers must gate on the bool, not on a non-zero value.
func (o *Overrides) PolicyIngestionBurstSizeBytes(userID, policy string) (int, bool) {
	pl, ok := o.policyOverride(userID, policy)
	if !ok {
		return 0, false
	}
	if pl.IngestionBurstSizeMB != nil {
		return int(*pl.IngestionBurstSizeMB * bytesInMB), true
	}
	if pl.InheritLimits {
		return o.IngestionBurstSizeBytes(userID), true
	}
	return 0, false
}

// PolicyPerStreamRateLimit returns the per-policy per-stream rate limit and whether the policy
// overrides it. When the policy sets only one of the rate/burst pair, the unset half falls back
// to the tenant's per-stream value — mirroring tenant overrides, where a tenant that sets only
// the rate keeps the default burst (Limits.UnmarshalYAML overlays the tenant YAML on the
// defaults). When neither is set, the limit is overridden only with inherit_limits: true, which
// returns the tenant's per-stream rate limit unchanged.
func (o *Overrides) PolicyPerStreamRateLimit(userID, policy string) (RateLimit, bool) {
	pl, ok := o.policyOverride(userID, policy)
	if !ok {
		return RateLimit{}, false
	}
	if pl.PerStreamRateLimit == nil && pl.PerStreamRateLimitBurst == nil {
		if pl.InheritLimits {
			return o.PerStreamRateLimit(userID), true
		}
		return RateLimit{}, false
	}
	rl := o.PerStreamRateLimit(userID)
	if pl.PerStreamRateLimit != nil {
		rl.Limit = rate.Limit(float64(pl.PerStreamRateLimit.Val()))
	}
	if pl.PerStreamRateLimitBurst != nil {
		rl.Burst = pl.PerStreamRateLimitBurst.Val()
	}
	return rl, true
}

// PolicyRejectPartialWrites returns whether pushes containing streams resolved to the policy must be
// rejected as a whole instead of being partially written. See PolicyOverridableLimits.RejectPartialWrites.
func (o *Overrides) PolicyRejectPartialWrites(userID, policy string) bool {
	pl, ok := o.policyOverride(userID, policy)
	return ok && pl.RejectPartialWrites
}

// PolicyShedBelowAvailableBurst returns the share of the tenant's burst that must stay available after
// the policy's streams are admitted, and whether the policy is sheddable at all.
// See PolicyOverridableLimits.ShedBelowAvailableBurst.
func (o *Overrides) PolicyShedBelowAvailableBurst(userID, policy string) (float64, bool) {
	pl, ok := o.policyOverride(userID, policy)
	if !ok || pl.ShedBelowAvailableBurst == nil {
		return 0, false
	}
	return *pl.ShedBelowAvailableBurst, true
}

// PolicyChunkIdlePeriod returns how long a chunk of the policy's streams may go without appends
// before ingesters flush it. It reports false when the policy does not set a positive period.
// See PolicyOverridableLimits.ChunkIdlePeriod.
func (o *Overrides) PolicyChunkIdlePeriod(userID, policy string) (time.Duration, bool) {
	pl, ok := o.policyOverride(userID, policy)
	if !ok || pl.ChunkIdlePeriod == nil || *pl.ChunkIdlePeriod <= 0 {
		return 0, false
	}
	return time.Duration(*pl.ChunkIdlePeriod), true
}

// PolicyShardStreams returns the effective shard_streams config for the policy (the tenant config
// with the policy's overrides applied) and whether the policy overrides shard_streams. The
// returned config is always usable (it is the tenant config when not overridden).
func (o *Overrides) PolicyShardStreams(userID, policy string) (shardstreams.Config, bool) {
	base := o.getOverridesForUser(userID).ShardStreams
	if pl, ok := o.policyOverride(userID, policy); ok && pl.ShardStreams != nil {
		return pl.ShardStreams.ApplyTo(base), true
	}
	return base, false
}
