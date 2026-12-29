// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package storage

import (
	"context"
	"log/slog"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/compute/metadata"
	"google.golang.org/api/option"
	"google.golang.org/api/option/internaloption"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
)

const (
	reasonCustomGRPCConn           = "custom_grpc_conn"
	reasonCustomGRPCConnPool       = "custom_grpc_conn_pool"
	reasonEndpointFetchError       = "endpoint_fetch_error"
	reasonXDSNotEnabled            = "xds_not_enabled"
	reasonOptionDisabled           = "option_disabled"
	reasonUnsupportedEndpoint      = "unsupported_endpoint"
	reasonEnvVarDisabled           = "env_disabled"
	reasonNotOnGCE                 = "not_on_gce"
	reasonNoAuth                   = "no_auth"
	reasonAPIKey                   = "api_key"
	reasonTokenFetchError          = "token_fetch_error"
	reasonNotDefaultServiceAccount = "not_default_service_account"
	reasonCustomHTTPClient         = "custom_http_client"
	reasonUndetermined             = "undetermined"
	reasonInternalError            = "internal_error"

	directPathDisableEnvVar                   = "GOOGLE_CLOUD_DISABLE_DIRECT_PATH"
	enableDirectPathXdsOverInterconnectEnvVar = "GOOGLE_CLOUD_ENABLE_DIRECT_PATH_XDS_OVER_INTERCONNECT"
	directPathInterconnectInfix               = "-direct."
	defaultGRPCEndpointTemplate               = "storage.UNIVERSE_DOMAIN:443"
	defaultGRPCMTLSEndpoint                   = "storage.mtls.googleapis.com:443"

	defaultKey             = "default"
	serviceAccountTokenKey = "instance/service-accounts/default/token"
)

var onGCE = metadata.OnGCE

// directPathDiagnostic evaluates the provided options and environment to determine
// why gRPC DirectPath (high-throughput VPC routing) is not being utilized.
func directPathDiagnostic(ctx context.Context, opts ...option.ClientOption) string {
	if disabled, _ := strconv.ParseBool(os.Getenv(directPathDisableEnvVar)); disabled {
		return reasonEnvVarDisabled
	}

	// Supply the same default endpoint options that gapic.NewClient adds so
	// default NewGRPCClient calls without option.WithEndpoint resolve
	// storage.<universe>:443 (or the mTLS default) instead of "".
	resolvedOpts := make([]option.ClientOption, 0, len(opts)+3)
	resolvedOpts = append(resolvedOpts,
		internaloption.WithDefaultEndpointTemplate(defaultGRPCEndpointTemplate),
		internaloption.WithDefaultMTLSEndpoint(defaultGRPCMTLSEndpoint),
		internaloption.WithDefaultUniverseDomain(defaultUniverseDomain),
	)
	resolvedOpts = append(resolvedOpts, opts...)
	res, err := internaloption.NewUnsafeResolver(resolvedOpts...)
	if err != nil {
		return reasonInternalError
	}

	if !res.ResolvedEnableDirectPath() {
		return reasonOptionDisabled
	}

	if res.ResolvedUniverseDomain() != defaultUniverseDomain {
		return reasonUnsupportedEndpoint
	}

	endpoint, err := res.ResolvedGRPCEndpoint()
	if err != nil {
		return reasonEndpointFetchError
	}

	if !isDirectPathCompatible(endpoint) {
		return reasonUnsupportedEndpoint
	}

	if !res.ResolvedEnableDirectPathXds() {
		return reasonXDSNotEnabled
	}

	if res.ResolvedGRPCConnIsCustom() {
		return reasonCustomGRPCConn
	}

	if res.ResolvedHTTPClientIsCustom() {
		return reasonCustomHTTPClient
	}

	if reason := credsDiagnostic(res); reason != "" {
		return reason
	}
	if interconnectRequested(res, endpoint) {
		return reasonUndetermined
	}
	if !onGCE() {
		return reasonNotOnGCE
	}
	return gceAuthDiagnostic()
}

func credsDiagnostic(res *internaloption.UnsafeResolver) string {
	if res.ResolvedWithoutAuthentication() {
		return reasonNoAuth
	}
	if res.ResolvedWithAPIKeyIsCustom() {
		return reasonAPIKey
	}
	return ""
}

func gceAuthDiagnostic() string {
	if _, err := metadata.Email(defaultKey); err != nil {
		return reasonNotDefaultServiceAccount
	}
	if _, err := metadata.Get(serviceAccountTokenKey); err != nil {
		return reasonTokenFetchError
	}
	return reasonUndetermined
}

// interconnectRequested mirrors auth/grpctransport.isDirectPathXdsOverInterconnectUsed
// so the diagnostic matches the transport's decision. Keep the two in sync.
func interconnectRequested(res *internaloption.UnsafeResolver, endpoint string) bool {
	if v, ok := os.LookupEnv(enableDirectPathXdsOverInterconnectEnvVar); ok {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return res.ResolvedEnableDirectPathXdsOverInterconnect() ||
		strings.Contains(endpoint, directPathInterconnectInfix) ||
		strings.Contains(endpoint, forceXDSQueryKey)
}

func isDirectPathCompatible(endpoint string) bool {
	if endpoint == "" {
		return false
	}
	// DirectPath requires no scheme, dns:///, or google-c2p:///.
	// Note: prepareDirectPathMetadata only attaches diagnostics when the target does not
	// start with google-c2p:///, but we permit it here for consistency with auth.checkDirectPathEndPoint.
	if strings.Contains(endpoint, "://") &&
		!strings.HasPrefix(endpoint, "dns:///") &&
		!strings.HasPrefix(endpoint, directPathEndpointPrefix) {
		return false
	}
	return true
}

const (
	transportCloudPath              = "CloudPath"
	transportDirectPath             = "DirectPath"
	transportDirectPathInterconnect = "DirectPathInterconnect"

	channelReadyTimeout   = 30 * time.Second
	unknownTelemetryValue = "(unknown)"
	forceXDSQueryKey      = "force-xds"
)

// connectivityWatcher is the subset of *grpc.ClientConn used to observe channel
// readiness.
type connectivityWatcher interface {
	Target() string
	GetState() connectivity.State
	Connect()
	WaitForStateChange(ctx context.Context, sourceState connectivity.State) bool
}

// startClientChannelTelemetry emits the startup transport configuration log and
// begins an asynchronous readiness watch on conn. It returns a stop function
// that cancels the watcher and waits for its goroutine to exit, or nil when
// telemetry is skipped (custom gRPC connection or INFO logging disabled).
func startClientChannelTelemetry(ctx context.Context, opts []option.ClientOption, conn *grpc.ClientConn, start time.Time) func() {
	if res, err := internaloption.NewUnsafeResolver(opts...); err == nil && res.ResolvedGRPCConnIsCustom() {
		return nil
	}
	logger := internaloption.GetLogger(opts)
	if !logger.Enabled(ctx, slog.LevelInfo) {
		return nil
	}
	logChannelConfiguration(ctx, logger, conn.Target())
	return watchChannelReady(ctx, logger, conn, start, channelReadyTimeout)
}

// logChannelConfiguration emits the client's requested gRPC transport once per
// SDK-managed client construction. It logs requested_transport_type rather than
// transport_type because no channel has connected yet, and logs authority as
// (unknown) because grpc.WithAuthority dial options are opaque and
// grpc.ClientConn does not expose its effective authority.
func logChannelConfiguration(ctx context.Context, logger *slog.Logger, endpoint string) {
	logger.InfoContext(
		ctx,
		"Configured gRPC transport.",
		"requested_transport_type", detectTransportType(endpoint),
		"endpoint", endpoint,
		"authority", unknownTelemetryValue,
		"grpc_version", grpc.Version,
	)
}

// watchChannelReady watches conn asynchronously until READY, SHUTDOWN, stop, or
// timeout. The watch uses an independent deadline context derived from
// context.Background() so the returned stop function does not retain the
// caller's startup context for the client's lifetime, while readiness logs pass
// context.WithoutCancel(ctx) to preserve caller context values for slog
// handlers without inheriting cancellation from ctx.
func watchChannelReady(ctx context.Context, logger *slog.Logger, conn connectivityWatcher, start time.Time, timeout time.Duration) func() {
	requested := detectTransportType(conn.Target())
	logCtx := context.WithoutCancel(ctx)
	watchCtx, cancel := context.WithTimeout(context.Background(), timeout)
	done := make(chan struct{})

	go func() {
		defer close(done)
		// Release the deadline timer immediately when the channel reaches READY
		// or SHUTDOWN, even if the client remains open for hours.
		defer cancel()

		for {
			if err := watchCtx.Err(); err != nil {
				logChannelReady(logCtx, logger, requested, time.Since(start), err.Error())
				return
			}
			state := conn.GetState()
			switch state {
			case connectivity.Ready:
				logChannelReady(logCtx, logger, requested, time.Since(start), "")
				return
			case connectivity.Shutdown:
				logChannelReady(logCtx, logger, requested, time.Since(start), "channel shut down")
				return
			case connectivity.Idle:
				// Safeguard on lazy/idle channels so readiness reflects channel
				// setup rather than waiting for the first RPC.
				conn.Connect()
			}
			if !conn.WaitForStateChange(watchCtx, state) {
				logChannelReady(logCtx, logger, requested, time.Since(start), watchCtx.Err().Error())
				return
			}
		}
	}()

	return func() {
		cancel()
		<-done
	}
}

func logChannelReady(ctx context.Context, logger *slog.Logger, requested string, elapsed time.Duration, failureStatus string) {
	elapsedMS := max(elapsed.Milliseconds(), 0)
	if failureStatus != "" {
		// Short-lived clients closed before connecting also reach this path, so
		// log at INFO and omit transport_type.
		logger.InfoContext(
			ctx,
			"gRPC channel [0] did not become ready.",
			"requested_transport_type", requested,
			"lb_policy", unknownTelemetryValue,
			"elapsed_ms", elapsedMS,
			"status", failureStatus,
		)
		return
	}
	msg := "gRPC channel [0] is ready" + channelReadyNote(requested) + "."
	logger.InfoContext(
		ctx,
		msg,
		"transport_type", requested,
		"requested_transport_type", requested,
		"lb_policy", unknownTelemetryValue,
		"elapsed_ms", elapsedMS,
	)
}

// detectTransportType classifies the channel transport from a dialed gRPC
// target URI. It requires the three-slash google-c2p:/// form produced by
// auth/grpctransport (case-insensitive per RFC 3986), and mirrors grpc-go's
// google-c2p resolver by checking key presence of "force-xds" in the parsed
// URL query to identify DirectPath over Interconnect.
func detectTransportType(target string) string {
	if !strings.HasPrefix(strings.ToLower(target), directPathEndpointPrefix) {
		return transportCloudPath
	}
	u, err := url.Parse(target)
	if err != nil {
		return transportCloudPath
	}
	if u.Query().Has(forceXDSQueryKey) {
		return transportDirectPathInterconnect
	}
	return transportDirectPath
}

func channelReadyNote(requested string) string {
	if requested != transportCloudPath {
		return ", but gRPC does not expose the LB policy, so transport_type assumes the requested transport"
	}
	return ""
}
