package httpapi

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/metrics"
	"github.com/sahilparekh/reya-browser/internal/tools"
	"github.com/sahilparekh/reya-browser/internal/webhook"
)

// Telemetry is the service's metrics and webhooks (*runtime.Service).
type Telemetry interface {
	// WriteMetrics writes the Prometheus text exposition.
	WriteMetrics(w io.Writer) error
	// ObserveCall counts a tool call ("" code when it succeeded).
	ObserveCall(tool string, d time.Duration, code string)
	// Webhooks describes the endpoints without their URLs' paths or their secrets.
	Webhooks() []webhook.EndpointInfo
	// TestWebhook sends one signed test event to an endpoint.
	TestWebhook(ctx context.Context, id string) (webhook.TestResult, error)
}

// CodeWebhookNotFound: no configured endpoint has this id.
const CodeWebhookNotFound action.Code = "WEBHOOK_NOT_FOUND"

// telemetryRoutes are operator routes only. /metrics takes the operator token: a scrape needs no
// agent identity, and agents have no use for the service's internals. Webhook endpoints are
// configuration, which agents may neither read nor change; there is no route that changes them.
func (s *Server) telemetryRoutes(add func(string, route)) {
	m := route{http.MethodGet: {classOperator, s.metrics}, http.MethodHead: {classOperator, s.metrics}}
	add("/metrics", m)
	add("/v1/metrics", m)
	add("/v1/webhooks", route{http.MethodGet: {classOperator, s.listWebhooks}})
	add("/v1/webhooks/{id}/test", route{http.MethodPost: {classOperator, s.testWebhook}})
}

func (s *Server) metrics(w http.ResponseWriter, r *http.Request) {
	if s.o.Telemetry == nil {
		s.write(w, r, fail(tools.CodeNotImplemented, "this service has no metrics", ""))
		return
	}
	var buf bytes.Buffer
	if err := s.o.Telemetry.WriteMetrics(&buf); err != nil {
		s.write(w, r, tools.ErrorResult(err))
		return
	}
	if err := s.auth.metrics.reg.WriteText(&buf); err != nil {
		s.write(w, r, tools.ErrorResult(err))
		return
	}
	if s.o.Cluster != nil {
		if err := s.o.Cluster.WriteMetrics(&buf); err != nil {
			s.write(w, r, tools.ErrorResult(err))
			return
		}
	}
	w.Header().Set("Content-Type", metrics.ContentType)
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(writeTimeout))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

func (s *Server) listWebhooks(w http.ResponseWriter, r *http.Request) {
	if s.o.Telemetry == nil {
		s.writeData(w, r, map[string]any{"webhooks": []webhook.EndpointInfo{}})
		return
	}
	s.writeData(w, r, map[string]any{"webhooks": s.o.Telemetry.Webhooks()})
}

func (s *Server) testWebhook(w http.ResponseWriter, r *http.Request) {
	if s.o.Telemetry == nil {
		s.writeStatus(w, r, fail(CodeWebhookNotFound, "no webhook endpoints are configured", "Add URLs to webhooks.urls and restart the service."), http.StatusNotFound)
		return
	}
	end, refused := s.begin()
	if refused != nil {
		s.write(w, r, refused)
		return
	}
	defer end()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(s.base, cancel)()
	res, err := s.o.Telemetry.TestWebhook(ctx, r.PathValue("id"))
	if errors.Is(err, webhook.ErrUnknownEndpoint) {
		s.writeStatus(w, r, fail(CodeWebhookNotFound, "no webhook endpoint has this id", "List them with GET /v1/webhooks or `reya-browser webhook list`."), http.StatusNotFound)
		return
	}
	if err != nil {
		s.write(w, r, tools.ErrorResult(err))
		return
	}
	s.writeData(w, r, res)
}

// instrumentTools returns a registry whose handlers report every call to t: the tool's name, how
// long it ran, and its error code. Nothing of the arguments or the result is reported.
func instrumentTools(reg *tools.Registry, t Telemetry) (*tools.Registry, error) {
	handlers := map[string]tools.Handler{}
	for _, spec := range reg.All() {
		h := spec.Handler
		if h == nil {
			continue
		}
		name := spec.Name
		handlers[name] = func(ctx context.Context, c *tools.Call) (res *tools.Result, err error) {
			start := time.Now()
			defer func() {
				code := ""
				switch p := recover(); {
				case p != nil:
					t.ObserveCall(name, time.Since(start), string(tools.CodeInternal))
					panic(p)
				case err != nil:
					code = string(action.CodeOf(err))
					if code == "" {
						code = string(tools.CodeInternal)
					}
				case res != nil && res.Error != nil:
					code = string(res.Error.Code)
				}
				t.ObserveCall(name, time.Since(start), code)
			}()
			return h(ctx, c)
		}
	}
	return reg.Bind(handlers)
}
