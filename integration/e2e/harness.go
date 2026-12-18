//go:build docker_e2e

package e2e

import (
	"bytes"
	_ "embed"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"text/template"
	"time"

	"github.com/grafana/e2e"
	e2edb "github.com/grafana/e2e/db"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/grafana/loki/v3/integration/client"
)

const (
	// defaultImage is the image `make test-e2e` builds. Set the LOKI_E2E_IMAGE environment
	// variable to test another image.
	defaultImage = "grafana/loki:e2e"

	httpPort   = 3100
	grpcPort   = 9095
	memberPort = 7946
	kafkaPort  = 9092

	// storageDir is where the services of the distributed deployment keep chunks and index files. It
	// is inside the directory the scenario shares with every container, so they all see the same
	// files, as they would see the same bucket.
	storageDir = e2e.ContainerSharedDir + "/storage"

	// tenant is the tenant the tests write to and read from.
	tenant = "smoke"
)

//go:embed single.yaml
var singleConfig string

//go:embed distributed.yaml
var distributedConfig string

// mode is a way to deploy Loki.
type mode string

const (
	// singleBinary runs the whole of Loki in one container.
	singleBinary mode = "single-binary"
	// distributed runs each component in its own container, with Kafka between the write and
	// the read path.
	distributed mode = "distributed"
)

var allModes = []mode{singleBinary, distributed}

// harness is a running Loki deployment.
type harness struct {
	mode     mode
	scenario *e2e.Scenario

	// writeURL and readURL are the base URLs of the component that takes pushes and of the one
	// that takes queries. In single binary mode they are the same.
	writeURL string
	readURL  string

	// ingester is the component that holds recently written data in memory. In single binary mode
	// it is the whole of Loki.
	ingester *e2e.HTTPService
}

// writer is a client for the push APIs.
func (h *harness) writer() *client.Client {
	return client.New(tenant, "", h.writeURL)
}

// reader is a client for the read APIs. The options apply to every request it sends.
func (h *harness) reader(opts ...client.Option) *client.Client {
	return client.New(tenant, "", h.readURL, opts...)
}

// waitQueryable waits until the ingester holds at least n streams, which is when everything
// written so far can be read. The write path is asynchronous in distributed mode, so a push that
// was accepted is not yet readable.
func (h *harness) waitQueryable(t *testing.T, n int) {
	t.Helper()

	require.NoError(t, h.ingester.WaitSumMetricsWithOptions(
		e2e.GreaterOrEqual(float64(n)), []string{"loki_ingester_memory_streams"}, e2e.WaitMissingMetrics))
}

// forEachMode runs fn as a subtest against every deployment mode, each with its own deployment.
func forEachMode(t *testing.T, fn func(t *testing.T, h *harness)) {
	t.Helper()
	for _, m := range allModes {
		t.Run(string(m), func(t *testing.T) {
			fn(t, startHarness(t, m))
		})
	}
}

func lokiImage() string {
	if image := os.Getenv("LOKI_E2E_IMAGE"); image != "" {
		return image
	}
	return defaultImage
}

// startHarness starts a deployment and waits until it is ready. It stops when the test ends.
func startHarness(t *testing.T, m mode) *harness {
	t.Helper()

	// Docker network names cannot contain a slash, which subtest names do.
	name := "e2e-loki-" + strings.NewReplacer("/", "-", "_", "-").Replace(strings.ToLower(t.Name()))
	if len(name) > 60 {
		name = name[:60]
	}
	scenario, err := e2e.NewScenario(name)
	require.NoError(t, err)
	t.Cleanup(scenario.Close)

	h := &harness{mode: m, scenario: scenario}
	switch m {
	case singleBinary:
		h.startSingleBinary(t)
	case distributed:
		h.startDistributed(t)
	default:
		t.Fatalf("unknown mode %q", m)
	}
	return h
}

func (h *harness) startSingleBinary(t *testing.T) {
	writeConfig(t, h.scenario, singleConfig, nil)

	loki := newLoki("loki", "-target=all", "-lbac.enabled=true")
	loki.build()
	require.NoError(t, h.scenario.StartAndWaitReady(loki))

	h.writeURL = "http://" + loki.Endpoint(httpPort)
	h.readURL = h.writeURL
	h.ingester = loki.HTTPService
}

func (h *harness) startDistributed(t *testing.T) {
	kafka := e2edb.NewKafka()
	require.NoError(t, h.scenario.StartAndWaitReady(kafka))
	waitForKafkaCoordinator(t, kafka.Endpoint(kafkaPort))

	var (
		distributor     = newLoki("distributor")
		ingester        = newLoki("ingester")
		patternIngester = newLoki("pattern-ingester")
		compactor       = newLoki("compactor", "-target=compactor")
		scheduler       = newLoki("query-scheduler")
		querier         = newLoki("querier")
		frontend        = newLoki("query-frontend")
	)
	// The containers run as a user other than the one running the tests, so open the directory up.
	storage := filepath.Join(h.scenario.SharedDir(), "storage")
	require.NoError(t, os.MkdirAll(storage, 0o777))
	require.NoError(t, os.Chmod(storage, 0o777))
	writeConfig(t, h.scenario, distributedConfig, map[string]string{
		"Storage":   storageDir,
		"Compactor": compactor.host(h.scenario),
		"Ingester":  ingester.host(h.scenario),
		"Scheduler": scheduler.host(h.scenario),
	})

	kafkaAddr := kafka.NetworkEndpoint(kafkaPort)
	lbacFlags := []string{"-lbac.enabled=true"}
	kafkaFlags := []string{
		"-kafka.writer.address=" + kafkaAddr,
		"-kafka.reader.address=" + kafkaAddr,
		"-kafka.topic=loki",
		"-ingester.kafka-ingestion-enabled=true",
		"-ingester.partition-ring.store=memberlist",
	}
	distributor.args = append([]string{
		"-target=distributor",
		"-distributor.kafka-writes-enabled=true",
		"-distributor.ingester-writes-enabled=false",
	}, kafkaFlags...)
	ingester.args = append([]string{
		"-target=ingester",
		"-ingester.lifecycler.ID=ingester-0", // a fixed ID makes this the owner of partition 0
		"-ingester.partition-ring.min-partition-owners-duration=0s",
	}, kafkaFlags...)
	patternIngester.args = []string{"-target=pattern-ingester"}
	scheduler.args = []string{"-target=query-scheduler"}
	// The querier reads recent data through the partition ring only with query-partition-ingesters,
	// and otherwise through the classic ingester ring, which this deployment does not use.
	querier.args = append([]string{"-target=querier", "-querier.query-partition-ingesters=true"}, kafkaFlags...)
	// The query-frontend cannot tail on its own, so it forwards tail requests to a querier.
	frontend.args = []string{"-target=query-frontend", "-frontend.tail-proxy-url=http://" + querier.host(h.scenario) + ":3100"}

	// The query-frontend only becomes ready once a querier is connected to the scheduler, so
	// wait for all of them together.
	services := []*lokiService{compactor, distributor, ingester, patternIngester, scheduler, querier, frontend}
	for _, s := range services {
		s.args = append(s.args, lbacFlags...)
		s.build()
	}
	require.NoError(t, h.scenario.Start(asServices(services)...))
	require.NoError(t, h.scenario.WaitReady(asServices(services)...))

	h.writeURL = "http://" + distributor.Endpoint(httpPort)
	h.readURL = "http://" + frontend.Endpoint(httpPort)
	h.ingester = ingester.HTTPService
}

// waitForKafkaCoordinator waits until Kafka can serve consumer groups. A broker answers metadata
// requests as soon as it starts, but it creates the topic that stores consumer group offsets only
// on the first request for a group, and a consumer that asks before then fails to start.
func waitForKafkaCoordinator(t *testing.T, addr string) {
	t.Helper()

	client, err := kgo.NewClient(kgo.SeedBrokers(addr))
	require.NoError(t, err)
	defer client.Close()

	require.Eventually(t, func() bool {
		// Brokers read the group from CoordinatorKey up to version 3 and from CoordinatorKeys from
		// version 4 on, and the client picks the version, so set both.
		const group = "smoke-test-warmup"
		req := kmsg.NewPtrFindCoordinatorRequest()
		req.CoordinatorKey = group
		req.CoordinatorKeys = []string{group}
		resp, err := req.RequestWith(t.Context(), client)
		if err != nil {
			return false
		}
		if resp.Version < 4 {
			return resp.ErrorCode == 0
		}
		return len(resp.Coordinators) == 1 && resp.Coordinators[0].ErrorCode == 0
	}, 30*time.Second, 500*time.Millisecond, "Kafka did not start serving consumer groups")
}

func asServices(ls []*lokiService) []e2e.Service {
	out := make([]e2e.Service, len(ls))
	for i, l := range ls {
		out[i] = l.HTTPService
	}
	return out
}

// lokiService is a Loki container. Its command line is filled in after it is created, because
// the config and the command lines of some services refer to the hostnames of others, so the
// container is created by build once the arguments are final.
type lokiService struct {
	*e2e.HTTPService
	name string
	args []string
}

func newLoki(name string, args ...string) *lokiService {
	return &lokiService{name: name, args: args}
}

// build creates the container from the current arguments.
func (l *lokiService) build() {
	// The image's entrypoint is the loki binary, so the command line is only flags. The first
	// flag takes the place of the command.
	config := "-config.file=" + filepath.Join(e2e.ContainerSharedDir, "loki.yaml")
	l.HTTPService = e2e.NewHTTPService(
		l.name,
		lokiImage(),
		e2e.NewCommand(config, l.args...),
		e2e.NewHTTPReadinessProbe(httpPort, "/ready", 200, 299),
		httpPort, grpcPort, memberPort,
	)
}

// host is the hostname of the service within the scenario's network.
func (l *lokiService) host(s *e2e.Scenario) string {
	return e2e.NetworkContainerHost(s.NetworkName(), l.name)
}

// writeConfig renders a config template to the directory the containers share.
func writeConfig(t *testing.T, s *e2e.Scenario, text string, data map[string]string) {
	t.Helper()

	tmpl, err := template.New("loki.yaml").Option("missingkey=error").Parse(text)
	require.NoError(t, err)
	var buf bytes.Buffer
	require.NoError(t, tmpl.Execute(&buf, data))
	require.NoError(t, os.WriteFile(filepath.Join(s.SharedDir(), "loki.yaml"), buf.Bytes(), 0o644))
}
