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
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"cloud.google.com/go/auth"
	"cloud.google.com/go/iam/apiv1/iampb"
	"cloud.google.com/go/storage/experimental"
	"cloud.google.com/go/storage/internal"
	"cloud.google.com/go/storage/internal/apiv2/storagepb"
	mexporter "github.com/GoogleCloudPlatform/opentelemetry-operations-go/exporter/metric"
	"go.opentelemetry.io/contrib/detectors/gcp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/exemplar"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	"golang.org/x/net/http/httpproxy"
	"golang.org/x/oauth2/google"

	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	"google.golang.org/api/option/internaloption"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"
)

const (
	storageOperationAttr   = "gcp.storage.operation"
	networkPathAttr        = "network.path"
	networkPathDirect      = "directpath"
	networkPathCloud       = "cloudpath"
	networkPathUnknown     = "unknown"
	networkIODirectionAttr = "network.io.direction"
	networkIOReceive       = "receive"
	networkIOTransmit      = "transmit"
)

func parseHostIP(addr string) netip.Addr {
	if h, _, err := net.SplitHostPort(addr); err == nil {
		addr = h
	}
	ip, _ := netip.ParseAddr(strings.TrimSuffix(strings.TrimPrefix(addr, "["), "]"))
	return ip.Unmap()
}

func isDirectPathIP(ip netip.Addr) bool {
	return ip.IsValid() && (directPathIPv4Range.Contains(ip) || directPathIPv6Range.Contains(ip))
}

func networkPathOfAddr(addr net.Addr) string {
	if addr == nil {
		return networkPathUnknown
	}
	var ip netip.Addr
	if tcp, ok := addr.(*net.TCPAddr); ok {
		ip, _ = netip.AddrFromSlice(tcp.IP)
		ip = ip.Unmap()
	} else {
		ip = parseHostIP(addr.String())
	}
	if !ip.IsValid() {
		return networkPathUnknown
	}
	if isDirectPathIP(ip) {
		return networkPathDirect
	}
	return networkPathCloud
}

func networkPathOfPeer(p *peer.Peer) string {
	if p == nil {
		return networkPathUnknown
	}
	return networkPathOfAddr(p.Addr)
}

// clientMetrics contains the OpenTelemetry metric instruments to record client-side metrics.
type clientMetrics struct {
	provider                  *sdkmetric.MeterProvider
	rpcClientCallDuration     metric.Float64Histogram
	httpClientRequestDuration metric.Float64Histogram
	duration                  metric.Float64Histogram
	operations                metric.Int64Counter
	attempts                  metric.Int64Counter
	requestBodySize           metric.Int64Histogram
	responseBodySize          metric.Int64Histogram
	ttfb                      metric.Float64Histogram
	errors                    metric.Int64Counter
	retries                   metric.Int64Counter
	activeRequests            metric.Int64UpDownCounter
	serverUnreached           metric.Int64Counter
	dnsLookupDuration         metric.Float64Histogram
	tcpConnectDuration        metric.Float64Histogram
	tlsHandshakeDuration      metric.Float64Histogram
	serverDuration            metric.Float64Histogram
	credentialRefreshDuration metric.Float64Histogram
	networkIO                 metric.Int64Counter
	stallDuration             metric.Float64Histogram
	attrCache                 metricAttrCache
}

func formatMetricWithPrefix(m metricdata.Metrics, prefix string) string {
	return prefix + strings.ReplaceAll(string(m.Name), ".", "/")
}

// formatClientMetricType maps OpenTelemetry instrument names to their registered
// Cloud Monitoring metric types under storage.googleapis.com/client/.
// Instruments prefixed with "gcp.storage.client." or "gcp.client." strip that
// prefix and convert dots to underscores (e.g. "gcp.client.request.duration" ->
// "storage.googleapis.com/client/request_duration"), while standard OTel
// transport metrics ("http.client.request.duration", "rpc.client.call.duration")
// convert dots to slashes.
func formatClientMetricType(m metricdata.Metrics) string {
	if name, ok := strings.CutPrefix(m.Name, "gcp.storage.client."); ok {
		return metricPrefix + strings.ReplaceAll(name, ".", "_")
	}
	if name, ok := strings.CutPrefix(m.Name, "gcp.client."); ok {
		return metricPrefix + strings.ReplaceAll(name, ".", "_")
	}
	return formatMetricWithPrefix(m, metricPrefix)
}

// isOtelMetricsEnabled checks if Otel metrics are enabled.
// The environment variable GOOGLE_CLOUD_GO_STORAGE_ENABLE_METRICS takes precedence
// over the config option. Note that if metrics are completely disabled via
// disableClientMetrics, this will always return false regardless of the environment variable.
func isOtelMetricsEnabled(config *storageConfig) bool {
	if config.disableClientMetrics {
		return false
	}
	if valStr, present := os.LookupEnv(envOtelMetrics); present {
		v, err := strconv.ParseBool(valStr)
		if err == nil {
			return v
		}
	}
	return config.enableOtelMetrics
}

// isOtelDebugMetricsEnabled checks if debug Otel metrics are enabled.
// The environment variable GOOGLE_CLOUD_GO_STORAGE_ENABLE_DEBUG_METRICS takes precedence
// over the config option. Note that if metrics are completely disabled via
// disableClientMetrics, this will always return false regardless of the environment variable.
func isOtelDebugMetricsEnabled(config *storageConfig) bool {
	if config.disableClientMetrics {
		return false
	}
	if valStr, present := os.LookupEnv(envOtelDebugMetrics); present {
		v, err := strconv.ParseBool(valStr)
		if err == nil {
			return v
		}
	}
	return config.enableOtelDebugMetrics
}

// monitoringClientOptions extracts safe Cloud Monitoring client options from
// the parent Storage client's options. It returns ok=false when Cloud
// Monitoring export should be skipped (unauthenticated/API-key clients, custom
// HTTP/gRPC transports, endpoint-only non-googleapis.com configs without a
// configured universe domain, missing resolved credentials, or invalid options).
func monitoringClientOptions(clientOpts []option.ClientOption, authCreds *auth.Credentials, googleCreds *google.Credentials) (opts []option.ClientOption, ok bool) {
	res, err := internaloption.NewUnsafeResolver(clientOpts...)
	if err != nil {
		return nil, false
	}
	if res.ResolvedWithoutAuthentication() || res.ResolvedWithAPIKeyIsCustom() || res.ResolvedGRPCConnIsCustom() || res.ResolvedHTTPClientIsCustom() {
		return nil, false
	}
	if authCreds == nil && googleCreds == nil {
		return nil, false
	}

	universeDomain := res.ResolvedUniverseDomain()
	if universeDomain == "googleapis.com" {
		ep, err := res.ResolvedGRPCEndpoint()
		if err != nil {
			return nil, false
		}
		if host := endpointHost(ep); host != "" && host != "googleapis.com" && !strings.HasSuffix(host, ".googleapis.com") {
			return nil, false
		}
	}

	opts = append(opts, option.WithUniverseDomain(universeDomain))
	if authCreds != nil {
		// Clone the struct value so subsequent in-place wrapping on the parent
		// client's credentials does not affect the Cloud Monitoring exporter.
		credsCopy := *authCreds
		opts = append(opts, option.WithAuthCredentials(&credsCopy))
	} else {
		opts = append(opts, option.WithCredentials(googleCreds))
	}
	return opts, true
}

func endpointHost(ep string) string {
	if ep == "" {
		return ""
	}
	if strings.Contains(ep, "://") {
		if u, err := url.Parse(ep); err == nil {
			ep = u.Host
		}
	}
	if h, _, err := net.SplitHostPort(ep); err == nil {
		return h
	}
	return ep
}

// newMetricsGCMExporter creates a Google Cloud Monitoring exporter targeting
// the storage.googleapis.com/Client monitored resource and
// storage.googleapis.com/client/ metric namespace via CreateServiceTimeSeries.
func newMetricsGCMExporter(ctx context.Context, projectID string, monitoringOpts ...option.ClientOption) (sdkmetric.Exporter, error) {
	exporter, err := mexporter.New(
		mexporter.WithProjectID(projectID),
		mexporter.WithMetricDescriptorTypeFormatter(formatClientMetricType),
		mexporter.WithCreateServiceTimeSeries(),
		mexporter.WithMonitoredResourceDescription(monitoredResourceName, storageMonitoredResourceLabels),
		mexporter.WithFilteredResourceAttributes(func(kv attribute.KeyValue) bool {
			return keepFilteredResourceAttribute(string(kv.Key))
		}),
		mexporter.WithMonitoringClientOptions(monitoringOpts...),
	)
	if err != nil {
		return nil, fmt.Errorf("storage: creating GCM exporter: %w", err)
	}
	return exporter, nil
}

// keepFilteredResourceAttribute reports whether an OpenTelemetry Resource
// attribute key should be promoted to a base metric label by the GCM exporter.
// Only the 3 client identity labels declared on storage.googleapis.com/client/*
// descriptors are promoted; environment/instance attributes live on the
// storage.googleapis.com/Client MonitoredResource.
func keepFilteredResourceAttribute(key string) bool {
	switch key {
	case "gcp.client.version", "gcp.client.service", "gcp.client.artifact":
		return true
	}
	return false
}

// metricBaseLabels returns the client identity resource attributes promoted to
// base metric labels by keepFilteredResourceAttribute.
func metricBaseLabels() []attribute.KeyValue {
	return []attribute.KeyValue{
		attribute.String("gcp.client.version", internal.Version),
		attribute.String("gcp.client.service", "storage"),
		attribute.String("gcp.client.artifact", "cloud.google.com/go/storage"),
	}
}

// buildMetricsResource builds the OpenTelemetry Resource carrying both the
// storage.googleapis.com/Client monitored resource labels (project_id, location,
// cloud_platform, host_id, instance_id, api) and the base metric labels.
func buildMetricsResource(ctx context.Context, projectID, api string, requireProject bool, opts ...resource.Option) (*resource.Resource, string, error) {
	detectedAttrs, err := resource.New(ctx, opts...)
	if err != nil && !errors.Is(err, resource.ErrPartialResource) {
		return nil, "", fmt.Errorf("storage: detecting metrics resource: %w", err)
	}
	smr, err := buildStorageMonitoredResource(projectID, api, requireProject, detectedAttrs)
	if err != nil {
		return nil, "", fmt.Errorf("storage: %w", err)
	}
	attrs := append(smr.resource.Attributes(), metricBaseLabels()...)
	merged, err := resource.Merge(detectedAttrs, resource.NewSchemaless(attrs...))
	if err != nil {
		return nil, "", fmt.Errorf("storage: merging metrics resource: %w", err)
	}
	return merged, smr.project, nil
}

// initMetrics initializes clientMetrics with a meter provider and registered exporter.
func initMetrics(ctx context.Context, projectID, api string, config *storageConfig) (*clientMetrics, func(), error) {
	var provider *sdkmetric.MeterProvider
	var ownProvider bool

	if config.meterProvider != nil {
		provider = config.meterProvider
	} else {
		hasCustomExporter := config.metricExporter != nil && *config.metricExporter != nil
		res, resolvedProject, err := buildMetricsResource(ctx, projectID, api, !hasCustomExporter, resource.WithDetectors(gcp.NewDetector()))
		if err != nil {
			return nil, nil, err
		}

		var exporter sdkmetric.Exporter
		if hasCustomExporter {
			exporter = *config.metricExporter
		} else {
			exporter, err = newMetricsGCMExporter(ctx, resolvedProject, config.monitoringOpts...)
			if err != nil {
				return nil, nil, err
			}
		}

		interval := time.Minute
		if config.metricInterval > 0 {
			interval = config.metricInterval
		}

		reader := sdkmetric.NewPeriodicReader(&exporterLogSuppressor{Exporter: exporter}, sdkmetric.WithInterval(interval))

		provider = sdkmetric.NewMeterProvider(
			sdkmetric.WithReader(reader),
			sdkmetric.WithResource(res),
			sdkmetric.WithExemplarFilter(exemplar.TraceBasedFilter),
			sdkmetric.WithView(
				sdkmetric.NewView(
					sdkmetric.Instrument{Name: "rpc.client.call.duration", Kind: sdkmetric.InstrumentKindHistogram},
					sdkmetric.Stream{Aggregation: sdkmetric.AggregationExplicitBucketHistogram{Boundaries: latencyHistogramBoundaries()}},
				),
				sdkmetric.NewView(
					sdkmetric.Instrument{Name: "http.client.request.duration", Kind: sdkmetric.InstrumentKindHistogram},
					sdkmetric.Stream{Aggregation: sdkmetric.AggregationExplicitBucketHistogram{Boundaries: latencyHistogramBoundaries()}},
				),
				sdkmetric.NewView(
					sdkmetric.Instrument{Name: "gcp.client.request.duration", Kind: sdkmetric.InstrumentKindHistogram},
					sdkmetric.Stream{Aggregation: sdkmetric.AggregationExplicitBucketHistogram{Boundaries: latencyHistogramBoundaries()}},
				),
				sdkmetric.NewView(
					sdkmetric.Instrument{Name: "gcp.storage.client.ttfb", Kind: sdkmetric.InstrumentKindHistogram},
					sdkmetric.Stream{Aggregation: sdkmetric.AggregationExplicitBucketHistogram{Boundaries: latencyHistogramBoundaries()}},
				),
				sdkmetric.NewView(
					sdkmetric.Instrument{Name: "gcp.storage.client.request.body.size", Kind: sdkmetric.InstrumentKindHistogram},
					sdkmetric.Stream{Aggregation: sdkmetric.AggregationExplicitBucketHistogram{Boundaries: sizeHistogramBoundaries()}},
				),
				sdkmetric.NewView(
					sdkmetric.Instrument{Name: "gcp.storage.client.response.body.size", Kind: sdkmetric.InstrumentKindHistogram},
					sdkmetric.Stream{Aggregation: sdkmetric.AggregationExplicitBucketHistogram{Boundaries: sizeHistogramBoundaries()}},
				),
				sdkmetric.NewView(
					sdkmetric.Instrument{Name: "gcp.storage.client.network.dns.lookup.duration", Kind: sdkmetric.InstrumentKindHistogram},
					sdkmetric.Stream{Aggregation: sdkmetric.AggregationExplicitBucketHistogram{Boundaries: latencyHistogramBoundaries()}},
				),
				sdkmetric.NewView(
					sdkmetric.Instrument{Name: "gcp.storage.client.network.tcp.connect.duration", Kind: sdkmetric.InstrumentKindHistogram},
					sdkmetric.Stream{Aggregation: sdkmetric.AggregationExplicitBucketHistogram{Boundaries: latencyHistogramBoundaries()}},
				),
				sdkmetric.NewView(
					sdkmetric.Instrument{Name: "gcp.storage.client.network.tls.handshake.duration", Kind: sdkmetric.InstrumentKindHistogram},
					sdkmetric.Stream{Aggregation: sdkmetric.AggregationExplicitBucketHistogram{Boundaries: latencyHistogramBoundaries()}},
				),
				sdkmetric.NewView(
					sdkmetric.Instrument{Name: "gcp.storage.client.server.duration", Kind: sdkmetric.InstrumentKindHistogram},
					sdkmetric.Stream{Aggregation: sdkmetric.AggregationExplicitBucketHistogram{Boundaries: latencyHistogramBoundaries()}},
				),
				sdkmetric.NewView(
					sdkmetric.Instrument{Name: "gcp.storage.client.auth.credential_refresh.duration", Kind: sdkmetric.InstrumentKindHistogram},
					sdkmetric.Stream{Aggregation: sdkmetric.AggregationExplicitBucketHistogram{Boundaries: latencyHistogramBoundaries()}},
				),
				sdkmetric.NewView(
					sdkmetric.Instrument{Name: "gcp.storage.client.stall.duration", Kind: sdkmetric.InstrumentKindHistogram},
					sdkmetric.Stream{Aggregation: sdkmetric.AggregationExplicitBucketHistogram{Boundaries: latencyHistogramBoundaries()}},
				),
			),
		)
		ownProvider = true
	}

	meter := provider.Meter("cloud.google.com/go/storage")
	// Standard and debug metrics are enabled independently. When only debug
	// metrics are enabled, the standard instruments are no-ops so nothing is
	// recorded or exported for them.
	stdMeter := meter
	if !isOtelMetricsEnabled(config) {
		stdMeter = noop.Meter{}
	}

	rpcDuration, err := stdMeter.Float64Histogram(
		"rpc.client.call.duration",
		metric.WithDescription("Duration of one gRPC request. Retries not included (Otel)"),
		metric.WithUnit("s"),
	)
	if err != nil {
		return nil, nil, err
	}

	httpDuration, err := stdMeter.Float64Histogram(
		"http.client.request.duration",
		metric.WithDescription("Duration of one HTTP client request. Retried not included (Otel)"),
		metric.WithUnit("s"),
	)
	if err != nil {
		return nil, nil, err
	}

	duration, err := stdMeter.Float64Histogram(
		"gcp.client.request.duration",
		metric.WithDescription("Latency of a client operation"),
		metric.WithUnit("s"),
	)
	if err != nil {
		return nil, nil, err
	}

	operations, err := stdMeter.Int64Counter(
		"gcp.storage.client.operations",
		metric.WithDescription("Number of GCS client operations"),
		metric.WithUnit("{operation}"),
	)
	if err != nil {
		return nil, nil, err
	}

	attempts, err := stdMeter.Int64Counter(
		"gcp.storage.client.attempts",
		metric.WithDescription("Number of GCS client attempts"),
		metric.WithUnit("{attempt}"),
	)
	if err != nil {
		return nil, nil, err
	}

	requestBodySize, err := stdMeter.Int64Histogram(
		"gcp.storage.client.request.body.size",
		metric.WithDescription("Size of GCS client request body"),
		metric.WithUnit("By"),
	)
	if err != nil {
		return nil, nil, err
	}

	responseBodySize, err := stdMeter.Int64Histogram(
		"gcp.storage.client.response.body.size",
		metric.WithDescription("Size of GCS client response body"),
		metric.WithUnit("By"),
	)
	if err != nil {
		return nil, nil, err
	}

	ttfb, err := stdMeter.Float64Histogram(
		"gcp.storage.client.ttfb",
		metric.WithDescription("Time to first byte of GCS client operations"),
		metric.WithUnit("s"),
	)
	if err != nil {
		return nil, nil, err
	}

	errors, err := stdMeter.Int64Counter(
		"gcp.storage.client.errors",
		metric.WithDescription("Number of GCS client errors"),
		metric.WithUnit("{error}"),
	)
	if err != nil {
		return nil, nil, err
	}

	retries, err := stdMeter.Int64Counter(
		"gcp.storage.client.retries",
		metric.WithDescription("Number of GCS client retry attempts"),
		metric.WithUnit("{retry}"),
	)
	if err != nil {
		return nil, nil, err
	}

	serverUnreached, err := stdMeter.Int64Counter(
		"gcp.storage.client.server.unreached",
		metric.WithDescription("Number of GCS requests that did not reach a Cloud Storage server"),
		metric.WithUnit("{request}"),
	)
	if err != nil {
		return nil, nil, err
	}

	var activeRequests metric.Int64UpDownCounter
	var dnsLookupDuration metric.Float64Histogram
	var tcpConnectDuration metric.Float64Histogram
	var tlsHandshakeDuration metric.Float64Histogram
	var serverDuration metric.Float64Histogram
	var credentialRefreshDuration metric.Float64Histogram

	var networkIO metric.Int64Counter
	var stallDuration metric.Float64Histogram

	if isOtelDebugMetricsEnabled(config) {
		networkIO, err = meter.Int64Counter(
			"gcp.storage.client.network.io",
			metric.WithDescription("Total bytes transmitted or received at the socket layer (gRPC only)"),
			metric.WithUnit("By"),
		)
		if err != nil {
			return nil, nil, err
		}

		stallDuration, err = meter.Float64Histogram(
			"gcp.storage.client.stall.duration",
			metric.WithDescription("Stall timeout duration before a read or write attempt was aborted"),
			metric.WithUnit("s"),
		)
		if err != nil {
			return nil, nil, err
		}

		credentialRefreshDuration, err = meter.Float64Histogram(
			"gcp.storage.client.auth.credential_refresh.duration",
			metric.WithDescription("Time taken to refresh access credentials"),
			metric.WithUnit("s"),
		)
		if err != nil {
			return nil, nil, err
		}
		activeRequests, err = meter.Int64UpDownCounter(
			"gcp.storage.client.request.active",
			metric.WithDescription("Number of active GCS client requests"),
			metric.WithUnit("{request}"),
		)
		if err != nil {
			return nil, nil, err
		}

		dnsLookupDuration, err = meter.Float64Histogram(
			"gcp.storage.client.network.dns.lookup.duration",
			metric.WithDescription("Time taken for DNS lookup"),
			metric.WithUnit("s"),
		)
		if err != nil {
			return nil, nil, err
		}

		tcpConnectDuration, err = meter.Float64Histogram(
			"gcp.storage.client.network.tcp.connect.duration",
			metric.WithDescription("Time taken for TCP connection"),
			metric.WithUnit("s"),
		)
		if err != nil {
			return nil, nil, err
		}

		tlsHandshakeDuration, err = meter.Float64Histogram(
			"gcp.storage.client.network.tls.handshake.duration",
			metric.WithDescription("Time taken to perform a TLS handshake"),
			metric.WithUnit("s"),
		)
		if err != nil {
			return nil, nil, err
		}

		serverDuration, err = meter.Float64Histogram(
			"gcp.storage.client.server.duration",
			metric.WithDescription("Server-reported request processing time"),
			metric.WithUnit("s"),
		)
		if err != nil {
			return nil, nil, err
		}
	}

	cm := &clientMetrics{
		provider:                  provider,
		rpcClientCallDuration:     rpcDuration,
		httpClientRequestDuration: httpDuration,
		duration:                  duration,
		operations:                operations,
		attempts:                  attempts,
		requestBodySize:           requestBodySize,
		responseBodySize:          responseBodySize,
		ttfb:                      ttfb,
		errors:                    errors,
		retries:                   retries,
		activeRequests:            activeRequests,
		serverUnreached:           serverUnreached,
		dnsLookupDuration:         dnsLookupDuration,
		tcpConnectDuration:        tcpConnectDuration,
		tlsHandshakeDuration:      tlsHandshakeDuration,
		serverDuration:            serverDuration,
		credentialRefreshDuration: credentialRefreshDuration,
		networkIO:                 networkIO,
		stallDuration:             stallDuration,
	}

	var cleanup func()
	if ownProvider {
		cleanup = func() {
			shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			provider.Shutdown(shutdownCtx)
		}
	}

	return cm, cleanup, nil
}

// grpcCodeToString maps a gRPC status code to its screaming-snake-case protocol name.
func grpcCodeToString(code codes.Code) string {
	switch code {
	case codes.OK:
		return "OK"
	case codes.Canceled:
		return "CANCELLED"
	case codes.Unknown:
		return "UNKNOWN"
	case codes.InvalidArgument:
		return "INVALID_ARGUMENT"
	case codes.DeadlineExceeded:
		return "DEADLINE_EXCEEDED"
	case codes.NotFound:
		return "NOT_FOUND"
	case codes.AlreadyExists:
		return "ALREADY_EXISTS"
	case codes.PermissionDenied:
		return "PERMISSION_DENIED"
	case codes.ResourceExhausted:
		return "RESOURCE_EXHAUSTED"
	case codes.FailedPrecondition:
		return "FAILED_PRECONDITION"
	case codes.Aborted:
		return "ABORTED"
	case codes.OutOfRange:
		return "OUT_OF_RANGE"
	case codes.Unimplemented:
		return "UNIMPLEMENTED"
	case codes.Internal:
		return "INTERNAL"
	case codes.Unavailable:
		return "UNAVAILABLE"
	case codes.DataLoss:
		return "DATA_LOSS"
	case codes.Unauthenticated:
		return "UNAUTHENTICATED"
	default:
		return "UNKNOWN"
	}
}

// isServerChecksumError reports whether err is the service rejecting a
// request because a CRC32C or MD5 checksum did not match, for example
// "Object crc32c mismatch: ..." (gRPC InvalidArgument) or
// "Provided CRC32C \"...\" doesn't match calculated CRC32C \"...\"" (HTTP 400).
func isServerChecksumError(err error, errStr string) bool {
	if !(strings.Contains(errStr, "crc32c") || strings.Contains(errStr, "md5")) || !strings.Contains(errStr, "match") {
		return false
	}
	var apiErr *googleapi.Error
	if errors.As(err, &apiErr) && apiErr.Code == http.StatusBadRequest {
		return true
	}
	if st, ok := status.FromError(err); ok {
		return st.Code() == codes.InvalidArgument || st.Code() == codes.DataLoss
	}
	return false
}

// credentialError marks an error returned while obtaining an access token
// (when metrics are enabled) so that it can be classified as
// AUTHENTICATION_ERROR regardless of the underlying cause (for example a
// metadata server connection failure). It is transparent to callers: Error(),
// Unwrap(), Timeout(), and Temporary() expose the original error's behavior.
type credentialError struct{ err error }

func (e *credentialError) Error() string { return e.err.Error() }
func (e *credentialError) Unwrap() error { return e.err }

func (e *credentialError) Timeout() bool {
	var ne net.Error
	return errors.As(e.err, &ne) && ne.Timeout()
}

func (e *credentialError) Temporary() bool {
	var ne net.Error
	return errors.As(e.err, &ne) && ne.Temporary()
}

// computeErrorType maps the request result to the standard error.type values.
func computeErrorType(err error, isHTTP bool, statusCode int64) string {
	// io.EOF signals the normal end of a gRPC stream or an HTTP response body
	// (where statusCode > 0), whereas an HTTP request that fails with io.EOF
	// before receiving a response (statusCode == 0) is a dropped connection.
	if err == nil || (errors.Is(err, io.EOF) && (!isHTTP || statusCode > 0)) {
		if isHTTP && statusCode >= 400 {
			return mapHTTPStatusCode(int(statusCode))
		}
		return "OK"
	}

	errStr := strings.ToLower(err.Error())
	// Match on the innermost error: *url.Error embeds the request URL, whose
	// bucket and object names must not influence classification.
	var uerr *url.Error
	if errors.As(err, &uerr) && uerr.Err != nil {
		errStr = strings.ToLower(uerr.Err.Error())
	}

	if errors.Is(err, context.Canceled) || strings.Contains(errStr, "context canceled") {
		return "CANCELLED"
	}

	var credErr *credentialError
	if errors.As(err, &credErr) {
		return "AUTHENTICATION_ERROR"
	}

	// Check *net.DNSError and *net.OpError{Op: "dial"} before
	// context.DeadlineExceeded so that DNS and TCP connect failures (including
	// dial timeouts) are classified as DNS_FAILURE and CONNECTION_ERROR rather
	// than generic TIMEOUT, allowing server.unreached to count them as
	// pre-server failures.
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return "DNS_FAILURE"
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return "CONNECTION_ERROR"
	}

	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errStallTimeout) {
		return "TIMEOUT"
	}

	// The not-found sentinels are returned without an underlying status, for
	// example by the HTTP XML reader on a 404 response.
	if errors.Is(err, ErrObjectNotExist) || errors.Is(err, ErrBucketNotExist) {
		return "NOT_FOUND"
	}

	if errors.Is(err, errChecksumMismatch) || isServerChecksumError(err, errStr) {
		return "CHECKSUM_MISMATCH"
	}

	// Prefer the status returned by the service over matching the error text,
	// which can contain resource names such as "my-key" or "geofence.json".
	if isHTTP {
		var apiErr *googleapi.Error
		if errors.As(err, &apiErr) && apiErr.Code > 0 {
			return mapHTTPStatusCode(apiErr.Code)
		}
		if statusCode >= 400 {
			return mapHTTPStatusCode(int(statusCode))
		}
	}
	var grpcType string
	if !isHTTP {
		if st, ok := status.FromError(err); ok && st.Code() != codes.OK {
			// gRPC reports a client-side deadline as a DeadlineExceeded status with
			// this message; other DeadlineExceeded statuses come from the service.
			if st.Code() == codes.DeadlineExceeded && strings.Contains(errStr, "context deadline exceeded") {
				return "TIMEOUT"
			}
			grpcType = grpcCodeToString(st.Code())
			// Unknown and Unavailable are also used for client-side and
			// network failures, which the message describes more precisely.
			if st.Code() != codes.Unknown && st.Code() != codes.Unavailable {
				return grpcType
			}
		}
	}

	if errType := errorTypeFromMessage(errStr); errType != "" {
		return errType
	}
	if grpcType != "" {
		return grpcType
	}
	return "UNKNOWN"
}

// errorTypeFromMessage classifies client-side and network errors by their
// lowercase error text. It returns "" if the text matches no known class.
func errorTypeFromMessage(errStr string) string {
	switch {
	case strings.Contains(errStr, "no such host") || strings.Contains(errStr, "no address"):
		return "DNS_FAILURE"
	case strings.Contains(errStr, "tls") || strings.Contains(errStr, "certificate") || strings.Contains(errStr, "x509") || strings.Contains(errStr, "authentication handshake failed"):
		return "TLS_FAILURE"
	case strings.Contains(errStr, "per-rpc creds"):
		return "AUTHENTICATION_ERROR"
	case strings.Contains(errStr, "connection refused") || strings.Contains(errStr, "connection reset") || strings.Contains(errStr, "dial tcp") || strings.Contains(errStr, "broken pipe") || strings.Contains(errStr, "eof") || strings.Contains(errStr, "closed network connection"):
		return "CONNECTION_ERROR"
	case strings.Contains(errStr, "timeout") || strings.Contains(errStr, "context deadline exceeded"):
		return "TIMEOUT"
	case strings.Contains(errStr, "auth") || strings.Contains(errStr, "credentials"):
		return "AUTHENTICATION_ERROR"
	}
	return ""
}

// refineCancelled labels attempts that the client aborted because of a dynamic
// read stall timeout or write chunk transfer timeout as TIMEOUT rather than
// CANCELLED, which would otherwise suggest that the application cancelled the
// request. Operation-level metrics and spans (startOperation and
// errorAttributes) do not need refineCancelled because executeWithReadStallTimeout
// and writeLoop return context.DeadlineExceeded and *stallTimeoutError directly.
func refineCancelled(ctx context.Context, errorType string) string {
	if errorType == "CANCELLED" {
		cause := context.Cause(ctx)
		if errors.Is(cause, errReadStallTimeout) || errors.Is(cause, errStallTimeout) {
			return "TIMEOUT"
		}
	}
	return errorType
}

// mapHTTPStatusCode converts an HTTP status code to a canonical API error string.
// If there is no direct mapping, it returns the numeric string.
func mapHTTPStatusCode(code int) string {
	switch code {
	case 400:
		return "INVALID_ARGUMENT"
	case 401:
		return "UNAUTHENTICATED"
	case 403:
		return "PERMISSION_DENIED"
	case 404:
		return "NOT_FOUND"
	case 408:
		return "DEADLINE_EXCEEDED"
	case 409:
		return "ABORTED"
	case 412:
		return "FAILED_PRECONDITION"
	case 416:
		return "OUT_OF_RANGE"
	case 429:
		return "RESOURCE_EXHAUSTED"
	case 499:
		return "CANCELLED"
	case 500:
		return "INTERNAL"
	case 501:
		return "UNIMPLEMENTED"
	case 502, 503:
		return "UNAVAILABLE"
	case 504:
		return "DEADLINE_EXCEEDED"
	default:
		return strconv.Itoa(code)
	}
}

func (cm *clientMetrics) activeRequestOpts(system, op, host string) []metric.AddOption {
	return cm.attrCache.get(metricAttrKey{
		shape:  attrShapeActiveReq,
		system: system,
		op:     op,
		server: host,
	}).add
}

func (cm *clientMetrics) recordTTFB(ctx context.Context, system, op, host, networkPath string, seconds float64) {
	if cm == nil || cm.ttfb == nil {
		return
	}
	opts := cm.attrCache.get(metricAttrKey{
		shape:       attrShapeOpPath,
		system:      system,
		op:          op,
		server:      host,
		networkPath: networkPath,
	})
	cm.ttfb.Record(ctx, seconds, opts.record...)
}

func (cm *clientMetrics) recordRPC(ctx context.Context, method, logicalMethod, host, path string, duration float64, err error) string {
	code := codes.OK
	if err != nil && !errors.Is(err, io.EOF) {
		code = status.Code(err)
	}
	statusStr := grpcCodeToString(code)
	rpcMethod := fullGRPCMethodName(method)
	errorType := refineCancelled(ctx, computeErrorType(err, false, int64(code)))

	rpcOpts := cm.attrCache.get(metricAttrKey{
		shape:       attrShapeRPCDuration,
		system:      "grpc",
		rpcMethod:   rpcMethod,
		statusStr:   statusStr,
		server:      host,
		networkPath: path,
		errorType:   errorType,
	})
	cm.rpcClientCallDuration.Record(ctx, duration, rpcOpts.record...)

	// Record standard attempt metric: gcp.storage.client.attempts.
	attemptOpts := cm.attrCache.get(metricAttrKey{
		shape:       attrShapeGRPCAttempt,
		system:      "grpc",
		op:          logicalMethod,
		statusStr:   statusStr,
		server:      host,
		networkPath: path,
		errorType:   errorType,
	})
	cm.attempts.Add(ctx, 1, attemptOpts.add...)

	// Record standard error metric: gcp.storage.client.errors.
	if err != nil && !errors.Is(err, io.EOF) {
		errOpts := cm.attrCache.get(metricAttrKey{
			shape:       attrShapeErrorPath,
			system:      "grpc",
			op:          logicalMethod,
			server:      host,
			networkPath: path,
			errorType:   errorType,
		})
		cm.errors.Add(ctx, 1, errOpts.add...)
	}
	cm.recordRetry(ctx, "grpc", logicalMethod, host, path, grpcRetryInfo(ctx), errorType)

	return errorType
}

func (cm *clientMetrics) recordHTTP(ctx context.Context, req *http.Request, resp *http.Response, duration float64, err error) string {
	statusCode := int64(0)
	if resp != nil {
		statusCode = int64(resp.StatusCode)
	}

	urlTemplate := computeURLTemplate(req.URL.Path, req.URL.Host)
	errorType := refineCancelled(ctx, computeErrorType(err, true, statusCode))

	opts := cm.attrCache.get(metricAttrKey{
		shape:       attrShapeHTTPDuration,
		system:      "http",
		httpMethod:  req.Method,
		urlTemplate: urlTemplate,
		statusCode:  statusCode,
		server:      stripPort(req.URL.Host),
		networkPath: networkPathCloud,
		errorType:   errorType,
	})
	cm.httpClientRequestDuration.Record(ctx, duration, opts.record...)
	return errorType
}

// computeURLTemplate extracts a parameterized template path for a given GCS HTTP request URL path.
func computeURLTemplate(path, host string) string {
	// Check for XML host-style: {bucket}.storage.googleapis.com.
	if strings.HasSuffix(host, ".storage.googleapis.com") && host != "storage.googleapis.com" {
		if path == "/" || path == "" {
			return "/"
		}
		return "/{object}"
	}

	// Check for XML path-style or JSON API.
	if !strings.HasPrefix(path, "/storage/") && !strings.HasPrefix(path, "/upload/") && !strings.HasPrefix(path, "/batch") {
		p := strings.TrimPrefix(path, "/")
		if p == "" {
			return "/"
		}
		if _, _, hasSlash := strings.Cut(p, "/"); !hasSlash {
			return "/{bucket}"
		}
		return "/{bucket}/{object}"
	}

	// JSON API: /storage/v1/b/bucket-name/o/object-name etc.
	bIdx := strings.Index(path, "/b/")
	if bIdx == -1 {
		return path
	}
	prefix := path[:bIdx+3]
	rest := path[bIdx+3:]

	_, oRest, hasSlash := strings.Cut(rest, "/")
	if !hasSlash {
		switch prefix {
		case "/storage/v1/b/":
			return "/storage/v1/b/{bucket}"
		case "/upload/storage/v1/b/":
			return "/upload/storage/v1/b/{bucket}"
		default:
			return prefix + "{bucket}"
		}
	}

	if oRest == "o" {
		switch prefix {
		case "/storage/v1/b/":
			return "/storage/v1/b/{bucket}/o"
		case "/upload/storage/v1/b/":
			return "/upload/storage/v1/b/{bucket}/o"
		default:
			return prefix + "{bucket}/o"
		}
	}
	if strings.HasPrefix(oRest, "o/") {
		switch prefix {
		case "/storage/v1/b/":
			return "/storage/v1/b/{bucket}/o/{object}"
		case "/upload/storage/v1/b/":
			return "/upload/storage/v1/b/{bucket}/o/{object}"
		default:
			return prefix + "{bucket}/o/{object}"
		}
	}

	return prefix + "{bucket}/" + oRest
}

// stripTargetScheme removes the scheme and optional authority prefix from a
// gRPC target (e.g. "dns:///host:port", "google-c2p:///host",
// "dns://authority/host").
func stripTargetScheme(target string) string {
	if _, rest, ok := strings.Cut(target, "://"); ok {
		target = rest
		if _, afterSlash, ok := strings.Cut(target, "/"); ok {
			target = afterSlash
		}
	}
	return target
}

// stripPort returns the host name of an HTTP host ("host:port") or a gRPC
// target ("dns:///host:port", "google-c2p:///host", "dns://authority/host"),
// without scheme, authority or port, for use as the server.address attribute.
func stripPort(host string) string {
	host = stripTargetScheme(host)
	if !strings.Contains(host, ":") {
		return host
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		return h
	}
	return strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
}

// metricsRoundTripper is an http.RoundTripper that wraps an underlying transport.
type metricsRoundTripper struct {
	base    http.RoundTripper
	metrics *clientMetrics
}

// monotonicOffsetNs returns the monotonic nanosecond offset since start,
// biased by +1 so 0 represents an unset timestamp.
func monotonicOffsetNs(start time.Time) int64 {
	return max(time.Since(start).Nanoseconds(), 0) + 1
}

type httpRequestTiming struct {
	startTime      time.Time
	getConnNs      atomic.Int64
	firstByteNs    atomic.Int64
	wroteRequestNs atomic.Int64
	trace          httptrace.ClientTrace
}

func (t *httpRequestTiming) initTrace() {
	t.trace = httptrace.ClientTrace{
		GetConn: func(string) {
			// Clear any timestamps recorded by a preceding hop sharing req's
			// context (for example a synchronous auth token refresh or transport
			// retry) and stamp getConnNs when the GCS connection attempt starts.
			t.getConnNs.Store(monotonicOffsetNs(t.startTime))
			t.wroteRequestNs.Store(0)
			t.firstByteNs.Store(0)
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				t.wroteRequestNs.Store(monotonicOffsetNs(t.startTime))
			} else {
				t.wroteRequestNs.Store(0)
			}
		},
		GotFirstResponseByte: func() {
			t.firstByteNs.Store(monotonicOffsetNs(t.startTime))
		},
	}
}

func (t *httpRequestTiming) ttfbSeconds(payloadUpload bool) (float64, bool) {
	gc, fb, wr := t.getConnNs.Load(), t.firstByteNs.Load(), t.wroteRequestNs.Load()
	endNs := time.Since(t.startTime).Nanoseconds()
	if fb > 0 {
		endNs = fb - 1
	}
	startNs := int64(0)
	if gc > 0 {
		startNs = gc - 1
	}
	if payloadUpload {
		if wr == 0 {
			// The server responded before the body was fully written (for
			// example an early 412), or WroteRequest never fired, so there
			// is no request-sent anchor and the elapsed time reflects upload
			// or framing rather than server TTFB.
			return 0, false
		}
		startNs = wr - 1
	}
	// WroteRequest runs in a deferred call on the transport's write
	// goroutine and can be stamped just after GotFirstResponseByte.
	return float64(max(endNs-startNs, 0)) / float64(time.Second), true
}

func (rt *metricsRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	logicalMethod := operationName(req.Context(), "Unknown")

	var decrementActiveRequests bool
	var host string
	var activeOpts []metric.AddOption
	if rt.metrics != nil {
		host = stripPort(req.URL.Host)
		if state := metricsStateFromContext(req.Context()); state != nil {
			state.setTarget(req.URL.Host)
		}
		if rt.metrics.activeRequests != nil {
			activeOpts = rt.metrics.activeRequestOpts("http", logicalMethod, host)
			rt.metrics.activeRequests.Add(req.Context(), 1, activeOpts...)
			decrementActiveRequests = true
		}
	}
	defer func() {
		if decrementActiveRequests && rt.metrics != nil && rt.metrics.activeRequests != nil {
			rt.metrics.activeRequests.Add(req.Context(), -1, activeOpts...)
		}
	}()

	startTime := time.Now()
	var timing *httpRequestTiming
	if rt.metrics != nil {
		timing = &httpRequestTiming{startTime: startTime}
		timing.initTrace()
		if rt.metrics.dnsLookupDuration != nil || rt.metrics.tcpConnectDuration != nil || rt.metrics.tlsHandshakeDuration != nil {
			var dnsStart, tlsStart time.Time
			var tcpStarts sync.Map

			timing.trace.DNSStart = func(info httptrace.DNSStartInfo) {
				dnsStart = time.Now()
			}
			timing.trace.DNSDone = func(info httptrace.DNSDoneInfo) {
				if rt.metrics.dnsLookupDuration != nil {
					start := dnsStart
					if !start.IsZero() {
						duration := time.Since(start).Seconds()
						rt.metrics.dnsLookupDuration.Record(req.Context(), duration, metric.WithAttributes(
							attribute.String("rpc.system.name", "http"),
							attribute.String("server.address", host),
						))
					}
				}
			}
			timing.trace.ConnectStart = func(network, addr string) {
				tcpStarts.Store(addr, time.Now())
			}
			timing.trace.ConnectDone = func(network, addr string, err error) {
				if err == nil && rt.metrics.tcpConnectDuration != nil {
					if startV, ok := tcpStarts.LoadAndDelete(addr); ok {
						duration := time.Since(startV.(time.Time)).Seconds()
						rt.metrics.tcpConnectDuration.Record(req.Context(), duration, metric.WithAttributes(
							attribute.String("rpc.system.name", "http"),
							attribute.String("server.address", host),
							attribute.String(networkPathAttr, networkPathCloud),
						))
					}
				}
			}
			timing.trace.TLSHandshakeStart = func() {
				tlsStart = time.Now()
			}
			timing.trace.TLSHandshakeDone = func(state tls.ConnectionState, err error) {
				if err == nil && rt.metrics.tlsHandshakeDuration != nil {
					start := tlsStart
					if !start.IsZero() {
						duration := time.Since(start).Seconds()
						rt.metrics.tlsHandshakeDuration.Record(req.Context(), duration, metric.WithAttributes(
							attribute.String("rpc.system.name", "http"),
							attribute.String("server.address", host),
							attribute.String(networkPathAttr, networkPathCloud),
						))
					}
				}
			}
		}
		req = req.WithContext(httptrace.WithClientTrace(req.Context(), &timing.trace))
	}

	resp, err := rt.base.RoundTrip(req)

	statusCode := int64(0)
	if resp != nil {
		statusCode = int64(resp.StatusCode)
	}
	errorType := refineCancelled(req.Context(), computeErrorType(err, true, statusCode))

	if rt.metrics != nil {
		// Record attempt.
		attemptOpts := rt.metrics.attrCache.get(metricAttrKey{
			shape:       attrShapeHTTPAttempt,
			system:      "http",
			op:          logicalMethod,
			statusCode:  statusCode,
			server:      host,
			networkPath: networkPathCloud,
			errorType:   errorType,
		})
		rt.metrics.attempts.Add(req.Context(), 1, attemptOpts.add...)

		// Record error if failed.
		if err != nil || (resp != nil && resp.StatusCode >= 400) {
			errOpts := rt.metrics.attrCache.get(metricAttrKey{
				shape:       attrShapeErrorPath,
				system:      "http",
				op:          logicalMethod,
				server:      host,
				networkPath: networkPathCloud,
				errorType:   errorType,
			})
			rt.metrics.errors.Add(req.Context(), 1, errOpts.add...)
		}
		rt.metrics.recordRetry(req.Context(), "http", logicalMethod, host, networkPathCloud, parseRetryInfo(req.Header.Values(xGoogHTTPHeaderKey)), errorType)

		rt.metrics.recordHTTPServerMetrics(req.Context(), resp, logicalMethod, host, errorType)

		// Record TTFB only when a server response was received. For object
		// payload uploads, measure from WroteRequest to GotFirstResponseByte so
		// TTFB excludes client upload transmission; for reads and metadata calls
		// (including those with a JSON body), measure from GetConn (excluding
		// preceding auth token refreshes) to GotFirstResponseByte.
		if err == nil && resp != nil {
			if ttfbSeconds, ok := timing.ttfbSeconds(isHTTPPayloadUpload(req, logicalMethod)); ok {
				rt.metrics.recordTTFB(req.Context(), "http", logicalMethod, host, networkPathCloud, ttfbSeconds)
			}
		}
	}

	if err != nil {
		if rt.metrics != nil {
			duration := time.Since(startTime).Seconds()
			rt.metrics.recordHTTP(req.Context(), req, nil, duration, err)
		}
		return nil, err
	}

	if resp.Body != nil {
		decrementActiveRequests = false
		resp.Body = &wrappedResponseBody{
			ReadCloser: resp.Body,
			startTime:  startTime,
			req:        req,
			resp:       resp,
			metrics:    rt.metrics,
			activeOpts: activeOpts,
		}
	} else {
		if rt.metrics != nil {
			duration := time.Since(startTime).Seconds()
			rt.metrics.recordHTTP(req.Context(), req, resp, duration, nil)
		}
	}
	return resp, nil
}

// isHTTPPayloadUpload reports whether req carries object data: a PUT or POST
// with a body that belongs to a write operation or targets the upload
// endpoint. The resumable session-initiation POST only carries JSON metadata,
// so it is treated like any other metadata call.
func isHTTPPayloadUpload(req *http.Request, logicalMethod string) bool {
	if (req.Method != http.MethodPut && req.Method != http.MethodPost) || req.Body == nil || req.Body == http.NoBody {
		return false
	}
	if logicalMethod != "WriteObject" && !strings.HasPrefix(req.URL.Path, "/upload/") {
		return false
	}
	if req.Method != http.MethodPost {
		return true
	}
	q := req.URL.Query()
	return !(q.Get("uploadType") == "resumable" && q.Get("upload_id") == "")
}

type wrappedResponseBody struct {
	io.ReadCloser
	startTime  time.Time
	req        *http.Request
	resp       *http.Response
	metrics    *clientMetrics
	activeOpts []metric.AddOption
	recorded   atomic.Bool
}

func (w *wrappedResponseBody) Read(p []byte) (n int, err error) {
	n, err = w.ReadCloser.Read(p)
	if err != nil {
		w.record(err)
	}
	return n, err
}

func (w *wrappedResponseBody) Close() error {
	err := w.ReadCloser.Close()
	w.record(err)
	return err
}

func (w *wrappedResponseBody) record(err error) {
	if w.recorded.CompareAndSwap(false, true) {
		duration := time.Since(w.startTime).Seconds()
		errorType := w.metrics.recordHTTP(w.req.Context(), w.req, w.resp, duration, err)
		if err != nil && !errors.Is(err, io.EOF) {
			// Remember mid-body read/decode failures so a subsequent attempt within
			// the same run() invocation (e.g. metadata JSON decode retries) is
			// attributed to this error rather than "UNKNOWN".
			metricsStateFromContext(w.req.Context()).retryState().recordFailure(parseRetryInfo(w.req.Header.Values(xGoogHTTPHeaderKey)), errorType)
		}

		if w.metrics.activeRequests != nil {
			w.metrics.activeRequests.Add(w.req.Context(), -1, w.activeOpts...)
		}
	}
}

func getLogicalMethod(method string) string {
	if idx := strings.LastIndex(method, "/"); idx != -1 {
		method = method[idx+1:]
	}
	switch method {
	case "BidiReadObject":
		return "ReadObject"
	case "BidiWriteObject", "StartResumableWrite", "QueryWriteStatus", "CancelResumableWrite":
		return "WriteObject"
	}
	return method
}

// operationName returns the logical operation for ctx, falling back to the
// operation derived from fallback.
func operationName(ctx context.Context, fallback string) string {
	if state := metricsStateFromContext(ctx); state != nil && state.method != "" {
		return state.method
	}
	return getLogicalMethod(fallback)
}

// uploadIDHeader is set on every HTTP and gRPC response served by Cloud
// Storage via GFE (for all operations, not only uploads). metadata.MD.Get
// lowercases its key lookup automatically, and http.Header.Get canonicalizes it.
const uploadIDHeader = "X-GUploader-UploadID"

var (
	directPathIPv4Range = netip.MustParsePrefix("34.126.0.0/18")
	directPathIPv6Range = netip.MustParsePrefix("2001:4860:8040::/42")
)

func isAmbiguousClientAbort(errorType string) bool {
	switch errorType {
	case "CANCELLED", "TIMEOUT", "DEADLINE_EXCEEDED":
		return true
	}
	return false
}

func isPreServerErrorType(errorType string) bool {
	switch errorType {
	case "AUTHENTICATION_ERROR", "TLS_FAILURE", "DNS_FAILURE", "CONNECTION_ERROR":
		return true
	}
	return false
}

// recordUnreached increments gcp.storage.client.server.unreached for an
// attempt that is positively known not to have reached a Cloud Storage server.
func (cm *clientMetrics) recordUnreached(ctx context.Context, system, method, host, networkPath, errType string) {
	opts := cm.attrCache.get(metricAttrKey{
		shape:       attrShapeErrorPath,
		system:      system,
		op:          method,
		server:      host,
		networkPath: networkPath,
		errorType:   errType,
	})
	cm.serverUnreached.Add(ctx, 1, opts.add...)
}

func (cm *clientMetrics) recordServerDuration(ctx context.Context, system, method, host, networkPath string, seconds float64) {
	if cm.serverDuration == nil {
		return
	}
	opts := cm.attrCache.get(metricAttrKey{
		shape:       attrShapeOpPath,
		system:      system,
		op:          method,
		server:      host,
		networkPath: networkPath,
	})
	cm.serverDuration.Record(ctx, seconds, opts.record...)
}

func (cm *clientMetrics) recordHTTPServerMetrics(ctx context.Context, resp *http.Response, logicalMethod, host, errorType string) {
	if cm.serverUnreached == nil {
		return
	}
	var gfeTime string
	var reached bool
	if resp != nil {
		gfeTime = resp.Header.Get("X-Goog-Gfe-Service-Time")
		reached = gfeTime != "" || resp.Header.Get(uploadIDHeader) != ""
	}
	if !reached {
		if resp == nil && isAmbiguousClientAbort(errorType) {
			return
		}
		cm.recordUnreached(ctx, "http", logicalMethod, host, networkPathCloud, errorType)
		return
	}
	if gfeTime != "" {
		if ms, err := strconv.ParseFloat(gfeTime, 64); err == nil {
			cm.recordServerDuration(ctx, "http", logicalMethod, host, networkPathCloud, ms/1000.0)
		}
	}
}

// grpcServerElapsed decodes the server elapsed time from the
// grpc-server-stats-bin trailer: version byte 0, field ID 0, then the
// elapsed time in nanoseconds as a little-endian uint64.
func grpcServerElapsed(md metadata.MD) (time.Duration, bool) {
	vals := md.Get("grpc-server-stats-bin")
	if len(vals) == 0 {
		return 0, false
	}
	b := []byte(vals[0])
	if len(b) != 10 || b[0] != 0 || b[1] != 0 {
		return 0, false
	}
	return time.Duration(binary.LittleEndian.Uint64(b[2:])), true
}

func (cm *clientMetrics) recordServerMetrics(ctx context.Context, headerMD, trailerMD metadata.MD, err error, logicalMethod, host, path string) {
	if cm.serverUnreached == nil {
		return
	}

	headerVals := headerMD.Get("x-goog-gfe-service-time")
	if len(headerVals) == 0 {
		headerVals = trailerMD.Get("x-goog-gfe-service-time")
	}
	var seconds float64
	var ok bool
	if len(headerVals) > 0 && headerVals[0] != "" {
		if ms, parseErr := strconv.ParseFloat(headerVals[0], 64); parseErr == nil {
			seconds, ok = ms/1000.0, true
		}
	}
	if !ok {
		if d, found := grpcServerElapsed(trailerMD); found {
			seconds, ok = d.Seconds(), true
		}
	}

	hasGFEUploadID := len(headerMD.Get(uploadIDHeader)) > 0 || len(trailerMD.Get(uploadIDHeader)) > 0
	directPath := path == networkPathDirect
	var reached bool
	if directPath {
		reached = ok || len(headerMD) > 0 || len(trailerMD) > 0 || err == nil || errors.Is(err, io.EOF)
	} else {
		reached = ok || hasGFEUploadID
	}

	if !reached {
		// On DirectPath, an error without server metadata is only proven
		// unreached for pre-server transport/auth failures; timeouts,
		// cancellations, or bare UNAVAILABLE ("transport is closing") are
		// ambiguous and skipped. On CloudPath, GFE always attaches uploadIDHeader
		// when reached, so only client-side aborts/timeouts are ambiguous.
		errType := refineCancelled(ctx, computeErrorType(err, false, int64(status.Code(err))))
		if directPath {
			if !isPreServerErrorType(errType) {
				return
			}
		} else if isAmbiguousClientAbort(errType) {
			return
		}
		cm.recordUnreached(ctx, "grpc", logicalMethod, host, path, errType)
		return
	}
	if ok {
		cm.recordServerDuration(ctx, "grpc", logicalMethod, host, path, seconds)
	}
}

// metricsInterceptors returns gRPC client interceptors.
func metricsInterceptors(cm *clientMetrics) (grpc.UnaryClientInterceptor, grpc.StreamClientInterceptor) {
	unary := func(ctx context.Context, method string, req, reply interface{}, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		logicalMethod := operationName(ctx, method)

		target := ""
		if cc != nil {
			target = cc.Target()
		}
		host := stripPort(target)
		if state := metricsStateFromContext(ctx); state != nil {
			state.setTarget(target)
			state.setRPCMethod(fullGRPCMethodName(method))
		}

		var activeOpts []metric.AddOption
		if cm.activeRequests != nil {
			activeOpts = cm.activeRequestOpts("grpc", logicalMethod, host)
			cm.activeRequests.Add(ctx, 1, activeOpts...)
			defer cm.activeRequests.Add(ctx, -1, activeOpts...)
		}

		var headerMD, trailerMD metadata.MD
		var p peer.Peer
		opts = append(opts, grpc.Header(&headerMD), grpc.Trailer(&trailerMD), grpc.Peer(&p))

		startTime := time.Now()
		err := invoker(ctx, method, req, reply, cc, opts...)

		path := networkPathOfPeer(&p)
		cm.recordServerMetrics(ctx, headerMD, trailerMD, err, logicalMethod, host, path)

		responded := err == nil || len(headerMD) > 0 || len(trailerMD) > 0
		duration := time.Since(startTime).Seconds()
		errorType := cm.recordRPC(ctx, method, logicalMethod, host, path, duration, err)
		// For unary calls that received a server response, record TTFB equal to
		// the attempt latency. Calls that failed with a transport, auth, timeout,
		// or cancel error after response headers arrived are skipped because their
		// duration reflects time to failure rather than first response.
		if responded && !isPreServerErrorType(errorType) && errorType != "TIMEOUT" && errorType != "CANCELLED" {
			cm.recordTTFB(ctx, "grpc", logicalMethod, host, path, duration)
		}
		return err
	}

	stream := func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		logicalMethod := operationName(ctx, method)

		target := ""
		if cc != nil {
			target = cc.Target()
		}
		host := stripPort(target)
		if state := metricsStateFromContext(ctx); state != nil {
			state.setTarget(target)
			state.setRPCMethod(fullGRPCMethodName(method))
		}

		var activeOpts []metric.AddOption
		if cm.activeRequests != nil {
			activeOpts = cm.activeRequestOpts("grpc", logicalMethod, host)
			cm.activeRequests.Add(ctx, 1, activeOpts...)
		}

		startTime := time.Now()
		clientStream, err := streamer(ctx, desc, cc, method, opts...)

		if err != nil {
			if cm.activeRequests != nil {
				cm.activeRequests.Add(ctx, -1, activeOpts...)
			}
			cm.recordServerMetrics(ctx, nil, nil, err, logicalMethod, host, networkPathUnknown)
			duration := time.Since(startTime).Seconds()
			cm.recordRPC(ctx, method, logicalMethod, host, networkPathUnknown, duration, err)
			return nil, err
		}

		return &wrappedClientStream{
			ClientStream:  clientStream,
			startTime:     startTime,
			method:        method,
			logicalMethod: logicalMethod,
			isWrite:       isWriteStreamMethod(method),
			host:          host,
			metrics:       cm,
			activeOpts:    activeOpts,
			ctx:           ctx,
			serverStreams: desc.ServerStreams,
			clientStreams: desc.ClientStreams,
		}, nil
	}

	return unary, stream
}

type wrappedClientStream struct {
	grpc.ClientStream
	startTime     time.Time
	firstFlushNs  atomic.Int64 // monotonic ns offset from startTime (+1 so 0 means unset)
	method        string
	logicalMethod string
	isWrite       bool
	host          string
	metrics       *clientMetrics
	activeOpts    []metric.AddOption
	ctx           context.Context
	recorded      atomic.Bool
	serverStreams bool
	clientStreams bool
	recordedTTFB  atomic.Bool
}

// isWriteStreamMethod reports whether method is a streaming object write RPC.
func isWriteStreamMethod(method string) bool {
	if idx := strings.LastIndex(method, "/"); idx != -1 {
		method = method[idx+1:]
	}
	return method == "WriteObject" || method == "BidiWriteObject"
}

// isWriteFlushMsg reports whether a write request elicits a server response:
// finish_write, state_lookup, or the opening message of an appendable
// BidiWriteObject stream (which always elicits an immediate server response,
// even when inline payload data is pipelined on the first message). Flush alone
// only persists data without eliciting a server response.
func isWriteFlushMsg(m interface{}) bool {
	switch req := m.(type) {
	case *storagepb.BidiWriteObjectRequest:
		if req.GetFinishWrite() || req.GetStateLookup() {
			return true
		}
		if req.GetAppendObjectSpec() != nil || req.GetWriteObjectSpec().GetAppendable() {
			return true
		}
	case *storagepb.WriteObjectRequest:
		if req.GetFinishWrite() {
			return true
		}
	}
	return false
}

func (w *wrappedClientStream) RecvMsg(m interface{}) error {
	err := w.ClientStream.RecvMsg(m)
	// Streams record TTFB on the first received message only. A stream that
	// ends with an error before any message has no first response to time.
	if err == nil {
		w.maybeRecordTTFB()
	}
	// For client-streaming streams (like WriteObject), the single successful RecvMsg call
	// returns the response and nil error, which marks the completion of the stream.
	isClientStreaming := !w.serverStreams && w.clientStreams
	if err != nil || isClientStreaming {
		w.record(err)
	}
	return err
}

// stampFirstFlush anchors write TTFB at the first request that elicits a
// server response. It stamps before send so a concurrent RecvMsg always sees an
// anchor, re-stamps once send returns, and clears the anchor if send fails.
// Later flushes never overwrite the first one. Note that SendMsg returns once
// the message is queued, so for requests that also carry data the anchor can
// include wire transmission of that message's payload.
func (w *wrappedClientStream) stampFirstFlush(send func() error) error {
	if !w.isWrite || w.recordedTTFB.Load() || w.firstFlushNs.Load() != 0 {
		return send()
	}
	pre := monotonicOffsetNs(w.startTime)
	if !w.firstFlushNs.CompareAndSwap(0, pre) {
		return send()
	}
	err := send()
	if err != nil {
		w.firstFlushNs.CompareAndSwap(pre, 0)
		return err
	}
	post := monotonicOffsetNs(w.startTime)
	w.firstFlushNs.CompareAndSwap(pre, post)
	return nil
}

func (w *wrappedClientStream) SendMsg(m interface{}) error {
	var err error
	if w.isWrite && isWriteFlushMsg(m) {
		err = w.stampFirstFlush(func() error { return w.ClientStream.SendMsg(m) })
	} else {
		err = w.ClientStream.SendMsg(m)
	}
	// gRPC returns io.EOF from SendMsg to indicate the stream terminated and
	// the real status must be fetched via RecvMsg. For client/bidi streams,
	// defer recording io.EOF here (which would be mapped to OK) so the
	// subsequent RecvMsg records the actual status. Record immediately when:
	//   - err is not io.EOF,
	//   - the RPC is server-streaming only (!w.clientStreams, e.g. generated
	//     ReadObject), where the stub discards the stream on SendMsg error
	//     without calling RecvMsg, or
	//   - w.ctx is already cancelled/timed out, where bidi receive loops may
	//     exit on <-ctx.Done() without calling RecvMsg again.
	if err != nil {
		if !errors.Is(err, io.EOF) {
			w.record(err)
		} else if w.ctx != nil && w.ctx.Err() != nil {
			w.record(status.FromContextError(w.ctx.Err()).Err())
		} else if !w.clientStreams {
			w.record(err)
		}
	}
	return err
}

// CloseSend half-closes the stream, which also elicits the final response of a
// write that did not send finish_write.
func (w *wrappedClientStream) CloseSend() error {
	return w.stampFirstFlush(w.ClientStream.CloseSend)
}

func (w *wrappedClientStream) record(err error) {
	if w.recorded.CompareAndSwap(false, true) {
		duration := time.Since(w.startTime).Seconds()
		var p *peer.Peer
		var headerMD, trailerMD metadata.MD
		if w.ClientStream != nil {
			p, _ = peer.FromContext(w.ClientStream.Context())
			headerMD, _ = w.ClientStream.Header()
			trailerMD = w.ClientStream.Trailer()
		}
		logicalMethod := w.logicalMethod
		if logicalMethod == "" {
			logicalMethod = operationName(w.ctx, w.method)
		}
		path := networkPathOfPeer(p)
		w.metrics.recordRPC(w.ctx, w.method, logicalMethod, w.host, path, duration, err)

		if w.metrics.activeRequests != nil {
			opts := w.activeOpts
			if len(opts) == 0 {
				opts = w.metrics.activeRequestOpts("grpc", logicalMethod, w.host)
			}
			w.metrics.activeRequests.Add(w.ctx, -1, opts...)
		}

		w.metrics.recordServerMetrics(w.ctx, headerMD, trailerMD, err, logicalMethod, w.host, path)
	}
}

func (w *wrappedClientStream) maybeRecordTTFB() {
	if w.recordedTTFB.Load() {
		return
	}

	// The first response from the server, whether it contains metadata,
	// persisted size, or actual content, indicates TTFB. For streaming writes,
	// measure from the first response-eliciting request (see isWriteFlushMsg and
	// CloseSend) so TTFB excludes client upload transmission and application
	// Write() intervals.
	if w.recordedTTFB.CompareAndSwap(false, true) {
		elapsedNs := time.Since(w.startTime).Nanoseconds()
		if w.isWrite {
			flushNs := w.firstFlushNs.Load()
			if flushNs == 0 {
				// The server responded before any response-eliciting write request
				// was sent (for example an early rejection while uploading chunks),
				// so elapsed time from stream open reflects client upload/idle time.
				return
			}
			elapsedNs -= flushNs - 1
		}
		duration := float64(max(elapsedNs, 0)) / float64(time.Second)
		logicalMethod := w.logicalMethod
		if logicalMethod == "" {
			logicalMethod = operationName(w.ctx, w.method)
		}
		var p *peer.Peer
		if w.ClientStream != nil {
			p, _ = peer.FromContext(w.ClientStream.Context())
		}
		w.metrics.recordTTFB(w.ctx, "grpc", logicalMethod, w.host, networkPathOfPeer(p), duration)
	}
}

type metricsKey struct{}

type apiMethodKey struct{}

// withAPIMethod records the outermost public SDK entrypoint name in ctx if one
// has not already been recorded.
func withAPIMethod(ctx context.Context, name string) context.Context {
	if ctx.Value(apiMethodKey{}) == nil {
		return context.WithValue(ctx, apiMethodKey{}, name)
	}
	return ctx
}

// apiMethodNames maps legacy span names used on public API calls to the
// exported Type.Method names reported in gcp.client.method.
var apiMethodNames = map[string]string{
	"Object.Writer":                     "Object.NewWriter",
	"Object.WriterFromAppendableObject": "Object.NewWriterFromAppendableObject",
	"Object.Reader":                     "Object.NewRangeReader",
	"Object.MultiRangeDownloader":       "Object.NewMultiRangeDownloader",
	"storage.IAM.Get":                   "IAM.Policy",
	"storage.IAM.Set":                   "IAM.SetPolicy",
	"storage.IAM.Test":                  "IAM.TestPermissions",
}

// defaultClientMethods maps logical operations whose public entrypoints do not
// open an operation trace span to their exported Type.Method names.
var defaultClientMethods = map[string]string{
	"GetServiceAccount":         "Client.ServiceAccount",
	"ListBuckets":               "Client.Buckets",
	"LockBucketRetentionPolicy": "Bucket.LockRetentionPolicy",
	"ListObjects":               "Bucket.Objects",
	"RestoreObject":             "Object.Restore",
	"MoveObject":                "Object.Move",
	"GetHMACKey":                "HMACKey.Get",
	"DeleteHMACKey":             "HMACKey.Delete",
	"UpdateHMACKey":             "HMACKey.Update",
	"CreateHMACKey":             "Client.CreateHMACKey",
	"ListHMACKeys":              "Client.ListHMACKeys",
}

func resolveAPIMethod(ctx context.Context, operation string) string {
	apiMethod, _ := ctx.Value(apiMethodKey{}).(string)
	if mapped, ok := apiMethodNames[apiMethod]; ok {
		return mapped
	}
	if apiMethod == "" {
		return defaultClientMethods[operation]
	}
	return apiMethod
}

type metricsState struct {
	target               atomic.Pointer[string]
	rpcMethod            atomic.Pointer[string]
	networkPath          atomic.Int32
	reqBodySizeRecorded  atomic.Bool
	respBodySizeRecorded atomic.Bool
	method               string
	apiMethod            string
	startTime            time.Time
	metrics              *clientMetrics
	isHTTP               bool
	recordOnce           sync.Once
	retryTracker         retryTracker
}

func (s *metricsState) retryState() *retryTracker {
	if s == nil {
		return nil
	}
	return &s.retryTracker
}

func (s *metricsState) recordRequestBodySize(ctx context.Context, operation string, total int64, err error) {
	if s == nil || s.metrics == nil {
		return
	}
	s.recordBodySize(ctx, s.metrics.requestBodySize, &s.reqBodySizeRecorded, operation, total, err)
}

func (s *metricsState) recordResponseBodySize(ctx context.Context, operation string, total int64, err error) {
	if s == nil || s.metrics == nil {
		return
	}
	s.recordBodySize(ctx, s.metrics.responseBodySize, &s.respBodySizeRecorded, operation, total, err)
}

// recordBodySize records total bytes to hist at most once per lifecycle via
// recorded. It returns before setting recorded when total == 0 && err != nil so
// failed empty opens/closes omit the metric while failed partial transfers (>0 B)
// still record.
func (s *metricsState) recordBodySize(ctx context.Context, hist metric.Int64Histogram, recorded *atomic.Bool, operation string, total int64, err error) {
	if hist == nil || (total == 0 && err != nil) || !recorded.CompareAndSwap(false, true) {
		return
	}
	apiMethod := s.apiMethod
	if apiMethod == "" || operation != s.method {
		apiMethod = resolveAPIMethod(ctx, operation)
	}
	opts := s.metrics.attrCache.get(metricAttrKey{
		shape:     attrShapeBodySize,
		system:    s.getSystemName(),
		op:        operation,
		server:    stripPort(s.getTarget()),
		apiMethod: apiMethod,
	})
	hist.Record(ctx, total, opts.record...)
}

func (s *metricsState) setTarget(t string) {
	if s == nil {
		return
	}
	if p := s.target.Load(); p != nil && *p == t {
		return
	}
	v := t
	s.target.Store(&v)
}

const (
	networkPathUnknownKind int32 = iota
	networkPathDirectKind
	networkPathCloudKind
)

func (s *metricsState) setNetworkPath(path string) {
	if s == nil {
		return
	}
	switch path {
	case networkPathDirect:
		s.networkPath.Store(networkPathDirectKind)
	case networkPathCloud:
		s.networkPath.Store(networkPathCloudKind)
	}
}

func (s *metricsState) getNetworkPath() string {
	if s == nil {
		return networkPathUnknown
	}
	if s.isHTTP {
		return networkPathCloud
	}
	switch s.networkPath.Load() {
	case networkPathDirectKind:
		return networkPathDirect
	case networkPathCloudKind:
		return networkPathCloud
	default:
		return networkPathUnknown
	}
}

// setRPCMethod records the last underlying gRPC method executed by the operation.
func (s *metricsState) setRPCMethod(m string) {
	if s == nil {
		return
	}
	if p := s.rpcMethod.Load(); p != nil && *p == m {
		return
	}
	v := m
	s.rpcMethod.Store(&v)
}

// getRPCMethod returns the last gRPC method executed by the operation, falling
// back to a v2-qualified name when no gRPC call ran (e.g. on HTTP).
func (s *metricsState) getRPCMethod() string {
	if s == nil {
		return ""
	}
	if p := s.rpcMethod.Load(); p != nil && *p != "" {
		return *p
	}
	return fullGRPCMethodName(s.method)
}

func (s *metricsState) getSystemName() string {
	if s == nil {
		return ""
	}
	if s.isHTTP {
		return "http"
	}
	return "grpc"
}

func (s *metricsState) getTarget() string {
	if s == nil {
		return ""
	}
	if p := s.target.Load(); p != nil {
		return *p
	}
	return ""
}

func contextWithMetricsState(ctx context.Context, state *metricsState) context.Context {
	return context.WithValue(ctx, metricsKey{}, state)
}

func metricsStateFromContext(ctx context.Context) *metricsState {
	if ctx == nil {
		return nil
	}
	if state, ok := ctx.Value(metricsKey{}).(*metricsState); ok {
		return state
	}
	return nil
}

func contextWithoutMetrics(ctx context.Context) context.Context {
	if ctx == nil {
		return nil
	}
	return context.WithValue(ctx, metricsKey{}, (*metricsState)(nil))
}

func (s *metricsState) recordOp(ctx context.Context, err error) {
	if s == nil || s.metrics == nil {
		return
	}
	s.recordOnce.Do(func() {
		duration := time.Since(s.startTime).Seconds()
		errorType := computeErrorType(err, s.isHTTP, 0)
		system := s.getSystemName()
		server := stripPort(s.getTarget())

		opOpts := s.metrics.attrCache.get(metricAttrKey{
			shape:     attrShapeOperation,
			system:    system,
			op:        s.method,
			server:    server,
			errorType: errorType,
			apiMethod: s.apiMethod,
		})
		s.metrics.operations.Add(ctx, 1, opOpts.add...)

		durOpts := s.metrics.attrCache.get(metricAttrKey{
			shape:     attrShapeOpDuration,
			system:    system,
			op:        s.method,
			server:    server,
			errorType: errorType,
			apiMethod: s.apiMethod,
			rpcMethod: s.getRPCMethod(),
		})
		s.metrics.duration.Record(ctx, duration, durOpts.record...)
	})
}

func (cm *clientMetrics) startOperation(ctx context.Context, method string, isHTTP bool) (context.Context, *metricsState) {
	if cm == nil {
		return ctx, nil
	}
	state := &metricsState{
		method:    method,
		apiMethod: resolveAPIMethod(ctx, method),
		startTime: time.Now(),
		metrics:   cm,
		isHTTP:    isHTTP,
	}
	return contextWithMetricsState(ctx, state), state
}

// startMetricsOp starts a client operation if OpenTelemetry metrics are enabled in ctx.
// It returns the updated context and the metricsState (or nil when metrics are disabled).
func startMetricsOp(ctx context.Context, method string, isHTTP bool) (context.Context, *metricsState) {
	if state := metricsStateFromContext(ctx); state != nil && state.metrics != nil {
		return state.metrics.startOperation(ctx, method, isHTTP)
	}
	return ctx, nil
}

// initClientMetrics initializes OpenTelemetry client metrics if enabled in config.
// It returns the metrics instance and its cleanup function, or nil if disabled or upon error.
func initClientMetrics(ctx context.Context, project, api string, config *storageConfig) (*clientMetrics, func()) {
	if !isOtelMetricsEnabled(config) && !isOtelDebugMetricsEnabled(config) {
		return nil, nil
	}
	cm, cleanup, err := initMetrics(ctx, project, api, config)
	if err != nil {
		log.Printf("Failed to enable metrics: %v", err)
		return nil, nil
	}
	return cm, cleanup
}

// metricsStorageClient wraps a storageClient and records client-level metrics.
type metricsStorageClient struct {
	storageClient
	metrics *clientMetrics
	isHTTP  bool
}

func (mc *metricsStorageClient) GetServiceAccount(ctx context.Context, project string, opts ...storageOption) (string, error) {
	ctx, state := mc.metrics.startOperation(ctx, "GetServiceAccount", mc.isHTTP)
	res, err := mc.storageClient.GetServiceAccount(ctx, project, opts...)
	state.recordOp(ctx, err)
	return res, err
}

func (mc *metricsStorageClient) CreateBucket(ctx context.Context, project, bucket string, attrs *BucketAttrs, enableObjectRetention *bool, opts ...storageOption) (*BucketAttrs, error) {
	ctx, state := mc.metrics.startOperation(ctx, "CreateBucket", mc.isHTTP)
	res, err := mc.storageClient.CreateBucket(ctx, project, bucket, attrs, enableObjectRetention, opts...)
	state.recordOp(ctx, err)
	return res, err
}

func (mc *metricsStorageClient) ListBuckets(ctx context.Context, project string, opts ...storageOption) *BucketIterator {
	ctx, _ = mc.metrics.startOperation(ctx, "ListBuckets", mc.isHTTP)
	return mc.storageClient.ListBuckets(ctx, project, opts...)
}

func (mc *metricsStorageClient) DeleteBucket(ctx context.Context, bucket string, conds *BucketConditions, opts ...storageOption) error {
	ctx, state := mc.metrics.startOperation(ctx, "DeleteBucket", mc.isHTTP)
	err := mc.storageClient.DeleteBucket(ctx, bucket, conds, opts...)
	state.recordOp(ctx, err)
	return err
}

func (mc *metricsStorageClient) GetBucket(ctx context.Context, bucket string, conds *BucketConditions, opts ...storageOption) (*BucketAttrs, error) {
	ctx, state := mc.metrics.startOperation(ctx, "GetBucket", mc.isHTTP)
	res, err := mc.storageClient.GetBucket(ctx, bucket, conds, opts...)
	state.recordOp(ctx, err)
	return res, err
}

func (mc *metricsStorageClient) UpdateBucket(ctx context.Context, bucket string, uattrs *BucketAttrsToUpdate, conds *BucketConditions, opts ...storageOption) (*BucketAttrs, error) {
	ctx, state := mc.metrics.startOperation(ctx, "UpdateBucket", mc.isHTTP)
	res, err := mc.storageClient.UpdateBucket(ctx, bucket, uattrs, conds, opts...)
	state.recordOp(ctx, err)
	return res, err
}

func (mc *metricsStorageClient) LockBucketRetentionPolicy(ctx context.Context, bucket string, conds *BucketConditions, opts ...storageOption) error {
	ctx, state := mc.metrics.startOperation(ctx, "LockBucketRetentionPolicy", mc.isHTTP)
	err := mc.storageClient.LockBucketRetentionPolicy(ctx, bucket, conds, opts...)
	state.recordOp(ctx, err)
	return err
}

func (mc *metricsStorageClient) ListObjects(ctx context.Context, bucket string, q *Query, opts ...storageOption) *ObjectIterator {
	ctx, _ = mc.metrics.startOperation(ctx, "ListObjects", mc.isHTTP)
	return mc.storageClient.ListObjects(ctx, bucket, q, opts...)
}

func (mc *metricsStorageClient) DeleteObject(ctx context.Context, bucket, object string, gen int64, conds *Conditions, opts ...storageOption) error {
	ctx, state := mc.metrics.startOperation(ctx, "DeleteObject", mc.isHTTP)
	err := mc.storageClient.DeleteObject(ctx, bucket, object, gen, conds, opts...)
	state.recordOp(ctx, err)
	return err
}

func (mc *metricsStorageClient) GetObject(ctx context.Context, params *getObjectParams, opts ...storageOption) (*ObjectAttrs, error) {
	ctx, state := mc.metrics.startOperation(ctx, "GetObject", mc.isHTTP)
	res, err := mc.storageClient.GetObject(ctx, params, opts...)
	state.recordOp(ctx, err)
	return res, err
}

func (mc *metricsStorageClient) UpdateObject(ctx context.Context, params *updateObjectParams, opts ...storageOption) (*ObjectAttrs, error) {
	ctx, state := mc.metrics.startOperation(ctx, "UpdateObject", mc.isHTTP)
	res, err := mc.storageClient.UpdateObject(ctx, params, opts...)
	state.recordOp(ctx, err)
	return res, err
}

func (mc *metricsStorageClient) RestoreObject(ctx context.Context, params *restoreObjectParams, opts ...storageOption) (*ObjectAttrs, error) {
	ctx, state := mc.metrics.startOperation(ctx, "RestoreObject", mc.isHTTP)
	res, err := mc.storageClient.RestoreObject(ctx, params, opts...)
	state.recordOp(ctx, err)
	return res, err
}

func (mc *metricsStorageClient) MoveObject(ctx context.Context, params *moveObjectParams, opts ...storageOption) (*ObjectAttrs, error) {
	ctx, state := mc.metrics.startOperation(ctx, "MoveObject", mc.isHTTP)
	res, err := mc.storageClient.MoveObject(ctx, params, opts...)
	state.recordOp(ctx, err)
	return res, err
}

func (mc *metricsStorageClient) ComposeObject(ctx context.Context, req *composeObjectRequest, opts ...storageOption) (*ObjectAttrs, error) {
	ctx, state := mc.metrics.startOperation(ctx, "ComposeObject", mc.isHTTP)
	res, err := mc.storageClient.ComposeObject(ctx, req, opts...)
	state.recordOp(ctx, err)
	return res, err
}

func (mc *metricsStorageClient) RewriteObject(ctx context.Context, req *rewriteObjectRequest, opts ...storageOption) (*rewriteObjectResponse, error) {
	ctx, state := mc.metrics.startOperation(ctx, "RewriteObject", mc.isHTTP)
	res, err := mc.storageClient.RewriteObject(ctx, req, opts...)
	state.recordOp(ctx, err)
	return res, err
}

func (mc *metricsStorageClient) NewRangeReader(ctx context.Context, params *newRangeReaderParams, opts ...storageOption) (*Reader, error) {
	ctx, state := mc.metrics.startOperation(ctx, "ReadObject", mc.isHTTP)
	r, err := mc.storageClient.NewRangeReader(ctx, params, opts...)
	if err != nil {
		state.recordOp(ctx, err)
		return nil, err
	}
	if state != nil {
		r.metricsState = state
	}
	return r, nil
}

func (mc *metricsStorageClient) OpenWriter(params *openWriterParams, opts ...storageOption) (internalWriter, error) {
	ctx, _ := mc.metrics.startOperation(params.ctx, "WriteObject", mc.isHTTP)
	params.ctx = ctx
	return mc.storageClient.OpenWriter(params, opts...)
}

func (mc *metricsStorageClient) NewMultiRangeDownloader(ctx context.Context, params *newMultiRangeDownloaderParams, opts ...storageOption) (*MultiRangeDownloader, error) {
	ctx, _ = mc.metrics.startOperation(ctx, "ReadObject", mc.isHTTP)
	return mc.storageClient.NewMultiRangeDownloader(ctx, params, opts...)
}

func (mc *metricsStorageClient) GetIamPolicy(ctx context.Context, resource string, version int32, opts ...storageOption) (*iampb.Policy, error) {
	ctx, state := mc.metrics.startOperation(ctx, "GetIamPolicy", mc.isHTTP)
	res, err := mc.storageClient.GetIamPolicy(ctx, resource, version, opts...)
	state.recordOp(ctx, err)
	return res, err
}

func (mc *metricsStorageClient) SetIamPolicy(ctx context.Context, resource string, policy *iampb.Policy, opts ...storageOption) error {
	ctx, state := mc.metrics.startOperation(ctx, "SetIamPolicy", mc.isHTTP)
	err := mc.storageClient.SetIamPolicy(ctx, resource, policy, opts...)
	state.recordOp(ctx, err)
	return err
}

func (mc *metricsStorageClient) TestIamPermissions(ctx context.Context, resource string, permissions []string, opts ...storageOption) ([]string, error) {
	ctx, state := mc.metrics.startOperation(ctx, "TestIamPermissions", mc.isHTTP)
	res, err := mc.storageClient.TestIamPermissions(ctx, resource, permissions, opts...)
	state.recordOp(ctx, err)
	return res, err
}

func (mc *metricsStorageClient) GetHMACKey(ctx context.Context, project, accessID string, opts ...storageOption) (*HMACKey, error) {
	ctx, state := mc.metrics.startOperation(ctx, "GetHMACKey", mc.isHTTP)
	res, err := mc.storageClient.GetHMACKey(ctx, project, accessID, opts...)
	state.recordOp(ctx, err)
	return res, err
}

func (mc *metricsStorageClient) ListHMACKeys(ctx context.Context, project string, serviceAccountEmail string, showDeletedKeys bool, opts ...storageOption) *HMACKeysIterator {
	ctx, _ = mc.metrics.startOperation(ctx, "ListHMACKeys", mc.isHTTP)
	return mc.storageClient.ListHMACKeys(ctx, project, serviceAccountEmail, showDeletedKeys, opts...)
}

func (mc *metricsStorageClient) UpdateHMACKey(ctx context.Context, project, serviceAccountEmail, accessID string, attrs *HMACKeyAttrsToUpdate, opts ...storageOption) (*HMACKey, error) {
	ctx, state := mc.metrics.startOperation(ctx, "UpdateHMACKey", mc.isHTTP)
	res, err := mc.storageClient.UpdateHMACKey(ctx, project, serviceAccountEmail, accessID, attrs, opts...)
	state.recordOp(ctx, err)
	return res, err
}

func (mc *metricsStorageClient) CreateHMACKey(ctx context.Context, project, serviceAccountEmail string, opts ...storageOption) (*HMACKey, error) {
	ctx, state := mc.metrics.startOperation(ctx, "CreateHMACKey", mc.isHTTP)
	res, err := mc.storageClient.CreateHMACKey(ctx, project, serviceAccountEmail, opts...)
	state.recordOp(ctx, err)
	return res, err
}

func (mc *metricsStorageClient) DeleteHMACKey(ctx context.Context, project, accessID string, opts ...storageOption) error {
	ctx, state := mc.metrics.startOperation(ctx, "DeleteHMACKey", mc.isHTTP)
	err := mc.storageClient.DeleteHMACKey(ctx, project, accessID, opts...)
	state.recordOp(ctx, err)
	return err
}

func (mc *metricsStorageClient) ListNotifications(ctx context.Context, bucket string, opts ...storageOption) (map[string]*Notification, error) {
	ctx, state := mc.metrics.startOperation(ctx, "ListNotifications", mc.isHTTP)
	res, err := mc.storageClient.ListNotifications(ctx, bucket, opts...)
	state.recordOp(ctx, err)
	return res, err
}

func (mc *metricsStorageClient) CreateNotification(ctx context.Context, bucket string, n *Notification, opts ...storageOption) (*Notification, error) {
	ctx, state := mc.metrics.startOperation(ctx, "CreateNotification", mc.isHTTP)
	res, err := mc.storageClient.CreateNotification(ctx, bucket, n, opts...)
	state.recordOp(ctx, err)
	return res, err
}

func (mc *metricsStorageClient) DeleteNotification(ctx context.Context, bucket string, id string, opts ...storageOption) error {
	ctx, state := mc.metrics.startOperation(ctx, "DeleteNotification", mc.isHTTP)
	err := mc.storageClient.DeleteNotification(ctx, bucket, id, opts...)
	state.recordOp(ctx, err)
	return err
}

func (mc *metricsStorageClient) DeleteDefaultObjectACL(ctx context.Context, bucket string, entity ACLEntity, opts ...storageOption) error {
	ctx, state := mc.metrics.startOperation(ctx, "DeleteDefaultObjectACL", mc.isHTTP)
	err := mc.storageClient.DeleteDefaultObjectACL(ctx, bucket, entity, opts...)
	state.recordOp(ctx, err)
	return err
}

func (mc *metricsStorageClient) ListDefaultObjectACLs(ctx context.Context, bucket string, opts ...storageOption) ([]ACLRule, error) {
	ctx, state := mc.metrics.startOperation(ctx, "ListDefaultObjectACLs", mc.isHTTP)
	res, err := mc.storageClient.ListDefaultObjectACLs(ctx, bucket, opts...)
	state.recordOp(ctx, err)
	return res, err
}

func (mc *metricsStorageClient) UpdateDefaultObjectACL(ctx context.Context, bucket string, entity ACLEntity, role ACLRole, opts ...storageOption) error {
	ctx, state := mc.metrics.startOperation(ctx, "UpdateDefaultObjectACL", mc.isHTTP)
	err := mc.storageClient.UpdateDefaultObjectACL(ctx, bucket, entity, role, opts...)
	state.recordOp(ctx, err)
	return err
}

func (mc *metricsStorageClient) DeleteBucketACL(ctx context.Context, bucket string, entity ACLEntity, opts ...storageOption) error {
	ctx, state := mc.metrics.startOperation(ctx, "DeleteBucketACL", mc.isHTTP)
	err := mc.storageClient.DeleteBucketACL(ctx, bucket, entity, opts...)
	state.recordOp(ctx, err)
	return err
}

func (mc *metricsStorageClient) ListBucketACLs(ctx context.Context, bucket string, opts ...storageOption) ([]ACLRule, error) {
	ctx, state := mc.metrics.startOperation(ctx, "ListBucketACLs", mc.isHTTP)
	res, err := mc.storageClient.ListBucketACLs(ctx, bucket, opts...)
	state.recordOp(ctx, err)
	return res, err
}

func (mc *metricsStorageClient) UpdateBucketACL(ctx context.Context, bucket string, entity ACLEntity, role ACLRole, opts ...storageOption) error {
	ctx, state := mc.metrics.startOperation(ctx, "UpdateBucketACL", mc.isHTTP)
	err := mc.storageClient.UpdateBucketACL(ctx, bucket, entity, role, opts...)
	state.recordOp(ctx, err)
	return err
}

func (mc *metricsStorageClient) DeleteObjectACL(ctx context.Context, bucket, object string, entity ACLEntity, opts ...storageOption) error {
	ctx, state := mc.metrics.startOperation(ctx, "DeleteObjectACL", mc.isHTTP)
	err := mc.storageClient.DeleteObjectACL(ctx, bucket, object, entity, opts...)
	state.recordOp(ctx, err)
	return err
}

func (mc *metricsStorageClient) ListObjectACLs(ctx context.Context, bucket, object string, opts ...storageOption) ([]ACLRule, error) {
	ctx, state := mc.metrics.startOperation(ctx, "ListObjectACLs", mc.isHTTP)
	res, err := mc.storageClient.ListObjectACLs(ctx, bucket, object, opts...)
	state.recordOp(ctx, err)
	return res, err
}

func (mc *metricsStorageClient) UpdateObjectACL(ctx context.Context, bucket, object string, entity ACLEntity, role ACLRole, opts ...storageOption) error {
	ctx, state := mc.metrics.startOperation(ctx, "UpdateObjectACL", mc.isHTTP)
	err := mc.storageClient.UpdateObjectACL(ctx, bucket, object, entity, role, opts...)
	state.recordOp(ctx, err)
	return err
}

func (mc *metricsStorageClient) Close() error {
	return mc.storageClient.Close()
}

func (mc *metricsStorageClient) fetchBucketMetadata(ctx context.Context, bucket string) (string, string, error) {
	return mc.storageClient.fetchBucketMetadata(ctx, bucket)
}

type dialInfo struct {
	doneTime    time.Time
	host        string
	networkPath string
}

type dialDoneContextKey struct{}

// grpcMetricsStatsHandler implements stats.Handler to capture TLS handshake duration
// and record the resolved remote network path for gRPC attempts.
type grpcMetricsStatsHandler struct {
	metrics   *clientMetrics
	dialTimes *sync.Map
}

func (h *grpcMetricsStatsHandler) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context {
	return ctx
}

func (h *grpcMetricsStatsHandler) HandleRPC(ctx context.Context, s stats.RPCStats) {
	if st, ok := s.(*stats.OutHeader); ok && st.RemoteAddr != nil {
		metricsStateFromContext(ctx).setNetworkPath(networkPathOfAddr(st.RemoteAddr))
	}
}

func dialConnKey(localAddr, remoteAddr net.Addr) string {
	return localAddr.String() + "|" + remoteAddr.String()
}

func (h *grpcMetricsStatsHandler) TagConn(ctx context.Context, info *stats.ConnTagInfo) context.Context {
	if info.LocalAddr != nil && info.RemoteAddr != nil && h.dialTimes != nil {
		if val, ok := h.dialTimes.LoadAndDelete(dialConnKey(info.LocalAddr, info.RemoteAddr)); ok {
			return context.WithValue(ctx, dialDoneContextKey{}, val)
		}
	}
	return ctx
}

func (h *grpcMetricsStatsHandler) HandleConn(ctx context.Context, s stats.ConnStats) {
	if _, ok := s.(*stats.ConnBegin); ok {
		if val := ctx.Value(dialDoneContextKey{}); val != nil {
			info := val.(dialInfo)
			if h.metrics != nil && h.metrics.tlsHandshakeDuration != nil {
				duration := time.Since(info.doneTime).Seconds()
				h.metrics.tlsHandshakeDuration.Record(context.Background(), duration, metric.WithAttributes(
					attribute.String("rpc.system.name", "grpc"),
					attribute.String("server.address", info.host),
					attribute.String(networkPathAttr, info.networkPath),
				))
			}
		}
	}
}

// countingConn wraps net.Conn below TLS to record socket-level wire bytes in
// gcp.storage.client.network.io and invoke onClose once when the socket closes
// so failed handshakes clean up dialTimes.
type countingConn struct {
	net.Conn
	io        metric.Int64Counter
	receive   []metric.AddOption
	transmit  []metric.AddOption
	closeOnce sync.Once
	onClose   func()
}

func newCountingConn(c net.Conn, networkIO metric.Int64Counter, host, path string, onClose func()) *countingConn {
	var receive, transmit []metric.AddOption
	if networkIO != nil {
		receive = []metric.AddOption{metric.WithAttributeSet(attribute.NewSet(
			attribute.String("rpc.system.name", "grpc"),
			attribute.String("server.address", host),
			attribute.String(networkPathAttr, path),
			attribute.String(networkIODirectionAttr, networkIOReceive),
		))}
		transmit = []metric.AddOption{metric.WithAttributeSet(attribute.NewSet(
			attribute.String("rpc.system.name", "grpc"),
			attribute.String("server.address", host),
			attribute.String(networkPathAttr, path),
			attribute.String(networkIODirectionAttr, networkIOTransmit),
		))}
	}
	return &countingConn{
		Conn:     c,
		io:       networkIO,
		receive:  receive,
		transmit: transmit,
		onClose:  onClose,
	}
}

func (c *countingConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if n > 0 && c.io != nil {
		c.io.Add(context.Background(), int64(n), c.receive...)
	}
	return n, err
}

func (c *countingConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	if n > 0 && c.io != nil {
		c.io.Add(context.Background(), int64(n), c.transmit...)
	}
	return n, err
}

func (c *countingConn) Close() error {
	if c.onClose != nil {
		c.closeOnce.Do(c.onClose)
	}
	return c.Conn.Close()
}

var (
	isDefaultDNSLookupHost = true
	dnsLookupHost          = func(ctx context.Context, host string) ([]string, error) {
		return net.DefaultResolver.LookupHost(ctx, host)
	}
	dnsNow = time.Now
)

// defaultGRPCUserTimeout matches DirectPath/gRPC default keepalive timeout
// (20s) when wrapping *net.TCPConn in countingConn prevents gRPC's own
// SetTCPUserTimeout type assertion.
const defaultGRPCUserTimeout = 20 * time.Second

func resolveGRPCTCPUserTimeout(kp *experimental.GRPCKeepaliveConfig, path string) time.Duration {
	if kp != nil {
		if kp.Timeout > 0 {
			return kp.Timeout
		}
		return defaultGRPCUserTimeout
	}
	if path == networkPathDirect {
		return defaultGRPCUserTimeout
	}
	return 0
}

// grpcNetworkMetricsDialOptions returns dial options that instrument DNS, TCP,
// TLS handshake, and socket-level network.io metrics.
func grpcNetworkMetricsDialOptions(host string, metrics *clientMetrics, kp *experimental.GRPCKeepaliveConfig) []option.ClientOption {
	dialOpts := grpcNetworkMetricsRawDialOptions(host, metrics, kp)
	if len(dialOpts) == 0 {
		return nil
	}
	opts := make([]option.ClientOption, 0, len(dialOpts))
	for _, do := range dialOpts {
		opts = append(opts, option.WithGRPCDialOption(do))
	}
	return opts
}

func grpcNetworkMetricsRawDialOptions(host string, metrics *clientMetrics, kp *experimental.GRPCKeepaliveConfig) []grpc.DialOption {
	if metrics == nil || (metrics.dnsLookupDuration == nil && metrics.tcpConnectDuration == nil && metrics.tlsHandshakeDuration == nil && metrics.networkIO == nil) {
		return nil
	}
	cleanHost := stripPort(host)
	var dialTimes sync.Map
	var lastDNSLookup atomic.Pointer[time.Time]

	dialer := func(ctx context.Context, addr string) (net.Conn, error) {
		// On CloudPath (non-DirectPath IP), sample DNS lookup duration for the
		// configured host asynchronously with a 60s cooldown so connection
		// bursts do not re-resolve on every socket dial and DNS probes never
		// delay the caller's TCP dial. Skip loopback dials when dnsLookupHost
		// is the default resolver so local test servers do not trigger external
		// DNS lookups.
		if metrics.dnsLookupDuration != nil && cleanHost != "" && net.ParseIP(cleanHost) == nil {
			ip := parseHostIP(addr)
			if !isDirectPathIP(ip) && (!ip.IsLoopback() || !isDefaultDNSLookupHost) {
				now := dnsNow()
				prev := lastDNSLookup.Load()
				if (prev == nil || now.Sub(*prev) >= time.Minute) && lastDNSLookup.CompareAndSwap(prev, &now) {
					go func() {
						lookupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
						defer cancel()
						dnsStart := time.Now()
						if _, err := dnsLookupHost(lookupCtx, cleanHost); err == nil {
							metrics.dnsLookupDuration.Record(lookupCtx, time.Since(dnsStart).Seconds(), metric.WithAttributes(
								attribute.String("rpc.system.name", "grpc"),
								attribute.String("server.address", cleanHost),
							))
						}
					}()
				}
			}
		}

		tcpStart := time.Now()
		var d net.Dialer
		conn, err := d.DialContext(ctx, "tcp", addr)
		if err == nil {
			path := networkPathOfAddr(conn.RemoteAddr())
			if metrics.tcpConnectDuration != nil {
				tcpDuration := time.Since(tcpStart).Seconds()
				metrics.tcpConnectDuration.Record(ctx, tcpDuration, metric.WithAttributes(
					attribute.String("rpc.system.name", "grpc"),
					attribute.String("server.address", cleanHost),
					attribute.String(networkPathAttr, path),
				))
			}
			var onClose func()
			if metrics.tlsHandshakeDuration != nil {
				connKey := dialConnKey(conn.LocalAddr(), conn.RemoteAddr())
				dialTimes.Store(connKey, dialInfo{doneTime: time.Now(), host: cleanHost, networkPath: path})
				onClose = func() {
					dialTimes.Delete(connKey)
				}
			}
			if metrics.networkIO != nil || onClose != nil {
				if timeout := resolveGRPCTCPUserTimeout(kp, path); timeout > 0 {
					_ = setTCPUserTimeout(conn, timeout)
				}
				conn = newCountingConn(conn, metrics.networkIO, cleanHost, path, onClose)
			}
		}

		return conn, err
	}

	sh := &grpcMetricsStatsHandler{
		metrics:   metrics,
		dialTimes: &dialTimes,
	}

	// Installing a custom grpc.WithContextDialer disables gRPC's built-in HTTP
	// proxy handling, so omit it when a proxy is configured for the target host.
	if hasProxyForTarget(host) {
		return []grpc.DialOption{grpc.WithStatsHandler(sh)}
	}

	return []grpc.DialOption{
		grpc.WithContextDialer(dialer),
		grpc.WithStatsHandler(sh),
	}
}

func hasProxyForTarget(target string) bool {
	if strings.HasPrefix(target, "unix:") {
		return false
	}
	target = stripTargetScheme(target)
	if target == "" {
		return false
	}
	proxyURL, err := httpproxy.FromEnvironment().ProxyFunc()(&url.URL{
		Scheme: "https",
		Host:   target,
	})
	return err == nil && proxyURL != nil
}

// metricsTokenProvider wraps an auth.TokenProvider and records
// gcp.storage.client.auth.credential_refresh.duration whenever a token fetch
// returns a new token or an error (ignoring repeated cached reads of the same
// token). Note: if the underlying TokenProvider refreshes tokens asynchronously
// in the background, the next Token() call returns the newly cached token in
// ~0s, so that rotation is recorded here with the fast cache-read duration
// rather than the background network latency.
type metricsTokenProvider struct {
	base    auth.TokenProvider
	metrics *clientMetrics
	last    atomic.Pointer[auth.Token]
}

func (p *metricsTokenProvider) Token(ctx context.Context) (*auth.Token, error) {
	if p.metrics == nil || p.metrics.credentialRefreshDuration == nil {
		tok, err := p.base.Token(ctx)
		if err != nil {
			return tok, &credentialError{err: err}
		}
		return tok, nil
	}
	start := time.Now()
	tok, err := p.base.Token(ctx)
	if err != nil {
		p.metrics.recordCredentialRefreshDuration(ctx, time.Since(start), err)
		return tok, &credentialError{err: err}
	}
	prev := p.last.Load()
	if (prev == nil || tok == nil || tok.Value != prev.Value || !tok.Expiry.Equal(prev.Expiry)) && (tok == nil || p.last.CompareAndSwap(prev, tok)) {
		p.metrics.recordCredentialRefreshDuration(ctx, time.Since(start), nil)
	}
	return tok, nil
}

// wrapAuthCredentials wraps an auth.Credentials object to track credential refresh durations.
// Note: We deliberately do not wrap legacy golang.org/x/oauth2/google.Credentials because
// it embeds unexported fields (e.g. universeDomain and its internal Mutex). Wrapping or copying
// it would either trigger go vet lock-copying errors or silently drop those unexported fields,
// which breaks Universe Domain resolution for legacy users.
func wrapAuthCredentials(c *auth.Credentials, m *clientMetrics) *auth.Credentials {
	if c == nil || c.TokenProvider == nil {
		return c
	}
	if mtp, ok := c.TokenProvider.(*metricsTokenProvider); ok {
		if m == nil || mtp.metrics == m {
			return c
		}
		clone := *c
		clone.TokenProvider = &metricsTokenProvider{base: mtp.base, metrics: m}
		return &clone
	}
	clone := *c
	clone.TokenProvider = &metricsTokenProvider{base: c.TokenProvider, metrics: m}
	return &clone
}

func (cm *clientMetrics) recordCredentialRefreshDuration(ctx context.Context, duration time.Duration, err error) {
	if cm == nil || cm.credentialRefreshDuration == nil {
		return
	}
	errorType := "OK"
	if err != nil {
		errorType = "AUTHENTICATION_ERROR"
		if errors.Is(err, context.Canceled) {
			errorType = "CANCELLED"
		} else if errors.Is(err, context.DeadlineExceeded) {
			errorType = "TIMEOUT"
		}
	}
	attrs := []attribute.KeyValue{attribute.String("error.type", errorType)}
	cm.credentialRefreshDuration.Record(ctx, duration.Seconds(), metric.WithAttributes(attrs...))
}

func fullGRPCMethodName(method string) string {
	method = strings.TrimPrefix(method, "/")
	if strings.Contains(method, "/") {
		return method
	}
	return "google.storage.v2.Storage/" + method
}

func (cm *clientMetrics) recordStallDuration(ctx context.Context, duration time.Duration, method string, systemName string, target string) {
	if cm == nil || cm.stallDuration == nil {
		return
	}
	state := metricsStateFromContext(ctx)
	operation := operationName(ctx, method)
	rpcMethod := fullGRPCMethodName(method)
	networkPath := networkPathCloud
	if systemName == "grpc" {
		networkPath = state.getNetworkPath()
	}
	opts := cm.attrCache.get(metricAttrKey{
		shape:       attrShapeStall,
		system:      systemName,
		op:          operation,
		rpcMethod:   rpcMethod,
		server:      target,
		networkPath: networkPath,
	})
	cm.stallDuration.Record(ctx, duration.Seconds(), opts.record...)
}

// maxMetricAttrCacheEntries bounds the per-client attribute set cache so
// unusual label cardinality cannot grow memory unboundedly. Once full, cache
// misses fall back to uncached option construction without dropping metrics.
const maxMetricAttrCacheEntries = 4096

type metricAttrShape uint8

const (
	attrShapeRPCDuration metricAttrShape = iota
	attrShapeGRPCAttempt
	attrShapeHTTPAttempt
	attrShapeHTTPDuration
	attrShapeOpPath // shared by ttfb and server.duration
	attrShapeOperation
	attrShapeOpDuration
	attrShapeBodySize
	attrShapeErrorPath // shared by errors, retries, and server.unreached
	attrShapeActiveReq
	attrShapeStall
)

type metricAttrKey struct {
	shape       metricAttrShape
	system      string
	op          string
	rpcMethod   string
	apiMethod   string
	httpMethod  string
	urlTemplate string
	server      string
	networkPath string
	statusStr   string
	statusCode  int64
	errorType   string
}

type cachedAttrOpts struct {
	record []metric.RecordOption
	add    []metric.AddOption
}

// metricAttrCache caches pre-built OpenTelemetry MeasurementOptions wrapping
// immutable attribute.Sets so hot-path metric recording avoids per-call slice
// allocations and attribute-set sorting. Cache hits are lock-free via sync.Map;
// cold misses serialize on mu to enforce maxMetricAttrCacheEntries.
type metricAttrCache struct {
	entries sync.Map // map[metricAttrKey]cachedAttrOpts
	full    atomic.Bool

	mu    sync.Mutex
	count int
}

func (c *metricAttrCache) size() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.count
}

func (c *metricAttrCache) get(key metricAttrKey) cachedAttrOpts {
	if c == nil {
		return buildCachedAttrOpts(key)
	}
	if v, ok := c.entries.Load(key); ok {
		return v.(cachedAttrOpts)
	}

	opts := buildCachedAttrOpts(key)
	if c.full.Load() {
		return opts
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if v, ok := c.entries.Load(key); ok {
		return v.(cachedAttrOpts)
	}
	if c.count >= maxMetricAttrCacheEntries {
		c.full.Store(true)
		return opts
	}
	c.entries.Store(key, opts)
	c.count++
	if c.count >= maxMetricAttrCacheEntries {
		c.full.Store(true)
	}
	return opts
}

func buildCachedAttrOpts(k metricAttrKey) cachedAttrOpts {
	var set attribute.Set
	switch k.shape {
	case attrShapeRPCDuration:
		set = attribute.NewSet(
			attribute.String("rpc.system.name", k.system),
			attribute.String("rpc.method", k.rpcMethod),
			attribute.String("rpc.response.status_code", k.statusStr),
			attribute.String("server.address", k.server),
			attribute.String(networkPathAttr, k.networkPath),
			attribute.String("error.type", k.errorType),
		)
	case attrShapeGRPCAttempt:
		set = attribute.NewSet(
			attribute.String("rpc.system.name", k.system),
			attribute.String(storageOperationAttr, k.op),
			attribute.String("rpc.response.status_code", k.statusStr),
			attribute.String("server.address", k.server),
			attribute.String(networkPathAttr, k.networkPath),
			attribute.String("error.type", k.errorType),
		)
	case attrShapeHTTPAttempt:
		set = attribute.NewSet(
			attribute.String("rpc.system.name", k.system),
			attribute.String(storageOperationAttr, k.op),
			attribute.Int64("http.response.status_code", k.statusCode),
			attribute.String("server.address", k.server),
			attribute.String(networkPathAttr, k.networkPath),
			attribute.String("error.type", k.errorType),
		)
	case attrShapeHTTPDuration:
		set = attribute.NewSet(
			attribute.String("rpc.system.name", k.system),
			attribute.String("http.request.method", k.httpMethod),
			attribute.String("url.template", k.urlTemplate),
			attribute.Int64("http.response.status_code", k.statusCode),
			attribute.String("server.address", k.server),
			attribute.String(networkPathAttr, k.networkPath),
			attribute.String("error.type", k.errorType),
		)
	case attrShapeOpPath:
		set = attribute.NewSet(
			attribute.String("rpc.system.name", k.system),
			attribute.String(storageOperationAttr, k.op),
			attribute.String("server.address", k.server),
			attribute.String(networkPathAttr, k.networkPath),
		)
	case attrShapeOperation:
		set = attribute.NewSet(
			attribute.String("rpc.system.name", k.system),
			attribute.String(storageOperationAttr, k.op),
			attribute.String("server.address", k.server),
			attribute.String("error.type", k.errorType),
			attribute.String("gcp.client.method", k.apiMethod),
		)
	case attrShapeOpDuration:
		set = attribute.NewSet(
			attribute.String("rpc.system.name", k.system),
			attribute.String(storageOperationAttr, k.op),
			attribute.String("server.address", k.server),
			attribute.String("error.type", k.errorType),
			attribute.String("gcp.client.method", k.apiMethod),
			attribute.String("rpc.method", k.rpcMethod),
		)
	case attrShapeBodySize:
		set = attribute.NewSet(
			attribute.String("rpc.system.name", k.system),
			attribute.String(storageOperationAttr, k.op),
			attribute.String("server.address", k.server),
			attribute.String("gcp.client.method", k.apiMethod),
		)
	case attrShapeErrorPath:
		set = attribute.NewSet(
			attribute.String("rpc.system.name", k.system),
			attribute.String(storageOperationAttr, k.op),
			attribute.String("server.address", k.server),
			attribute.String(networkPathAttr, k.networkPath),
			attribute.String("error.type", k.errorType),
		)
	case attrShapeActiveReq:
		set = attribute.NewSet(
			attribute.String(storageOperationAttr, k.op),
			attribute.String("rpc.system.name", k.system),
			attribute.String("server.address", k.server),
		)
	case attrShapeStall:
		set = attribute.NewSet(
			attribute.String("rpc.system.name", k.system),
			attribute.String(storageOperationAttr, k.op),
			attribute.String("rpc.method", k.rpcMethod),
			attribute.String("server.address", k.server),
			attribute.String(networkPathAttr, k.networkPath),
		)
	}
	opt := metric.WithAttributeSet(set)
	return cachedAttrOpts{
		record: []metric.RecordOption{opt},
		add:    []metric.AddOption{opt},
	}
}
