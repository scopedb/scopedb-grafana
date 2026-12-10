package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/grafana/grafana-plugin-sdk-go/backend"
	"github.com/grafana/grafana-plugin-sdk-go/data"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
)

const testID = "01989a4e-4ee2-7e63-87a5-65ac3b5161dc"

func envelope(status, extra string) string {
	return fmt.Sprintf(`{"statement_id":"%s","status":"%s","created_at":"2026-09-28T00:00:00Z","progress":{}%s}`, testID, status, extra)
}

func testDS(t *testing.T, handler http.HandlerFunc) *Datasource {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	cfg, _ := json.Marshal(settings{Endpoint: server.URL, TimeoutSeconds: 1})
	instance, err := NewDatasource(context.Background(), backend.DataSourceInstanceSettings{JSONData: cfg, DecryptedSecureJSONData: map[string]string{"apiKey": "test-secret"}})
	require.NoError(t, err)
	ds := instance.(*Datasource)
	require.NoError(t, ds.configErr)
	t.Cleanup(ds.Dispose)
	return ds
}

func TestFrameTypesAndNulls(t *testing.T) {
	ds := testDS(t, func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/v1/statements", r.URL.Path)
		require.Equal(t, "Bearer test-secret", r.Header.Get("Authorization"))
		fmt.Fprint(w, envelope("finished", `,"result_set":{"metadata":{"fields":[{"name":"time","data_type":"timestamp"},{"name":"n","data_type":"int"},{"name":"active","data_type":"boolean"},{"name":"big","data_type":"uint"},{"name":"obj","data_type":"object"},{"name":"ratio","data_type":"float"}],"num_rows":2},"format":"json","rows":[["2026-09-28T08:00:00+08:00","2","true","18446744073709551615","{\"a\":1}","1.5"],[null,null,null,null,null,null]]}`))
	})
	rs, queryID, err := ds.execute(context.Background(), "test query")
	require.NoError(t, err)
	require.Equal(t, testID, queryID)
	f, err := toFrame("A", rs)
	require.NoError(t, err)
	require.Equal(t, "A", f.RefID)
	require.Equal(t, []data.FieldType{data.FieldTypeNullableTime, data.FieldTypeNullableFloat64, data.FieldTypeNullableBool, data.FieldTypeNullableString, data.FieldTypeNullableString, data.FieldTypeNullableFloat64},
		[]data.FieldType{f.Fields[0].Type(), f.Fields[1].Type(), f.Fields[2].Type(), f.Fields[3].Type(), f.Fields[4].Type(), f.Fields[5].Type()})
	for _, field := range f.Fields {
		require.True(t, field.NilAt(1))
	}
	require.Equal(t, "18446744073709551615", *f.Fields[3].At(0).(*string))
	require.Equal(t, time.Date(2026, 9, 28, 0, 0, 0, 0, time.UTC), *f.Fields[0].At(0).(*time.Time))
}

func TestResultValidation(t *testing.T) {
	limitRows := "[" + strings.Repeat("[],", 10000) + "[]]"
	for _, tc := range []struct{ name, extra, want string }{
		{"empty", `,"result_set":{"metadata":{"fields":[{"name":"n","data_type":"int"}],"num_rows":0},"format":"json","rows":[]}`, ""},
		{"width", `,"result_set":{"metadata":{"fields":[{"name":"n","data_type":"int"}],"num_rows":1},"format":"json","rows":[[]]}`, "schema length"},
		{"count", `,"result_set":{"metadata":{"fields":[],"num_rows":1},"format":"json","rows":[]}`, "row"},
		{"limit", `,"result_set":{"metadata":{"fields":[],"num_rows":10001},"format":"json","rows":` + limitRows + `}`, "10,000"},
		{"bad type", `,"result_set":{"metadata":{"fields":[{"name":"n","data_type":"int"}],"num_rows":1},"format":"json","rows":[["oops"]]}`, "invalid int"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ds := testDS(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, envelope("finished", tc.extra)) })
			rs, _, err := ds.execute(context.Background(), "test")
			if err != nil {
				if tc.want == "" {
					require.NoError(t, err)
				}
				require.ErrorContains(t, err, tc.want)
				return
			}
			f, err := toFrame("A", rs)
			if tc.want == "" {
				require.NoError(t, err)
				require.Equal(t, 0, f.Rows())
			} else {
				require.ErrorContains(t, err, tc.want)
			}
		})
	}
}

func TestLifecycle(t *testing.T) {
	for _, mode := range []string{"success", "failed", "server-cancelled", "timeout", "caller-cancel", "lost-submit", "cancel-failed"} {
		t.Run(mode, func(t *testing.T) {
			var polls, cancels atomic.Int32
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ds := testDS(t, func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/cancel") {
					cancels.Add(1)
					require.NoError(t, r.Context().Err(), "cleanup must use a fresh context")
					if mode == "cancel-failed" {
						w.WriteHeader(500)
						fmt.Fprint(w, `{"error":{"code":"internal_server_error","message":"failed cleanup"}}`)
						return
					}
					fmt.Fprintf(w, `{"statement_id":%q,"status":"cancelled"}`, testID)
					return
				}
				if r.Method == "POST" {
					decoder, err := zstd.NewReader(r.Body)
					require.NoError(t, err)
					defer decoder.Close()
					var body map[string]any
					require.NoError(t, json.NewDecoder(decoder).Decode(&body))
					require.Nil(t, body["statement_id"])
					require.Nil(t, body["exec_timeout"])
					require.InDelta(t, 0.08, body["timeout_seconds"], 1e-6)
					if mode == "lost-submit" {
						<-r.Context().Done()
						return
					}
					fmt.Fprint(w, envelope("running", ""))
					return
				}
				polls.Add(1)
				switch mode {
				case "success":
					fmt.Fprint(w, envelope("finished", `,"result_set":{"metadata":{"fields":[{"name":"ok","data_type":"int"}],"num_rows":1},"format":"json","rows":[["1"]]}`))
				case "failed":
					fmt.Fprint(w, envelope("failed", `,"error":{"code":"bad_request","message":"syntax test-secret error"}`))
				case "server-cancelled":
					fmt.Fprint(w, envelope("cancelled", ""))
				default:
					if mode == "caller-cancel" {
						cancel()
					}
					fmt.Fprint(w, envelope("running", ""))
				}
			})
			ds.timeout = 80 * time.Millisecond
			result, _, err := ds.execute(ctx, "SELECT 1 AS ok")
			switch mode {
			case "success":
				require.NoError(t, err)
				require.NotNil(t, result)
				require.Zero(t, cancels.Load())
			case "failed", "server-cancelled":
				require.Error(t, err)
				require.Zero(t, cancels.Load())
				require.NotContains(t, ds.safeError(err), "test-secret")
			case "lost-submit":
				require.Error(t, err)
				require.Zero(t, cancels.Load())
				require.ErrorIs(t, err, context.DeadlineExceeded)
			default:
				require.Error(t, err)
				require.Equal(t, int32(1), cancels.Load())
				if mode == "caller-cancel" {
					require.ErrorIs(t, err, context.Canceled)
				} else {
					require.ErrorIs(t, err, context.DeadlineExceeded)
				}
				if mode == "cancel-failed" {
					require.Contains(t, err.Error(), "could not be confirmed")
				}
			}
		})
	}
}

func TestErrorsStayOnTheirRefID(t *testing.T) {
	ds := testDS(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, envelope("finished", `,"result_set":{"metadata":{"fields":[{"name":"ok","data_type":"int"}],"num_rows":1},"format":"json","rows":[["1"]]}`))
	})
	res, err := ds.QueryData(context.Background(), &backend.QueryDataRequest{Queries: []backend.DataQuery{
		{RefID: "A", JSON: json.RawMessage(`{"queryText":"SELECT 1 AS ok"}`)},
		{RefID: "B", JSON: json.RawMessage(`{"queryText":""}`)},
	}})
	require.NoError(t, err)
	require.Len(t, res.Responses["A"].Frames, 1)
	require.Error(t, res.Responses["B"].Error)
}

func TestHealthGuidesConnectionRecovery(t *testing.T) {
	for _, tc := range []struct {
		status int
		code   string
	}{{401, "unauthorized"}, {403, "forbidden"}} {
		ds := testDS(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.status)
			fmt.Fprintf(w, `{"error":{"code":%q,"message":"test-secret rejected"}}`, tc.code)
		})
		result, err := ds.CheckHealth(context.Background(), nil)
		require.NoError(t, err)
		require.Equal(t, backend.HealthStatusError, result.Status)
		require.Contains(t, result.Message, "Check the API key")
		require.NotContains(t, result.Message, "test-secret")
	}
	server := httptest.NewServer(http.NotFoundHandler())
	cfg, err := json.Marshal(settings{Endpoint: server.URL})
	require.NoError(t, err)
	server.Close()
	instance, err := NewDatasource(context.Background(), backend.DataSourceInstanceSettings{
		JSONData: cfg, DecryptedSecureJSONData: map[string]string{"apiKey": "test-secret"},
	})
	require.NoError(t, err)
	ds := instance.(*Datasource)
	t.Cleanup(ds.Dispose)
	result, err := ds.CheckHealth(context.Background(), nil)
	require.NoError(t, err)
	require.Equal(t, backend.HealthStatusError, result.Status)
	require.Contains(t, result.Message, "network access from the Grafana server")
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	result, err = ds.CheckHealth(ctx, nil)
	require.NoError(t, err)
	require.Contains(t, result.Message, "timeout under Advanced")
}

func TestCatalogRoutesAndErrors(t *testing.T) {
	ds := testDS(t, func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "Bearer test-secret", r.Header.Get("Authorization"))
		w.Header().Set("ETag", `"v1"`)
		switch r.URL.Path {
		case "/v1/catalog":
			fmt.Fprint(w, `{"databases":[{"name":"analytics","comment":null,"schemas":[]}]}`)
		case "/v1/catalog/databases/analytics":
			fmt.Fprint(w, `{"name":"analytics","schemas":[{"name":"public","tables":[]}]}`)
		case "/v1/catalog/databases/analytics/schemas/public":
			fmt.Fprint(w, `{"name":"public","tables":[{"name":"events","columns":[]}]}`)
		case "/v1/catalog/databases/analytics/schemas/public/tables/events":
			fmt.Fprint(w, `{"name":"events","columns":[{"name":"ts","data_type":"timestamp"}]}`)
		default:
			w.WriteHeader(404)
		}
	})
	for _, tc := range []struct {
		req, want string
	}{
		{"/databases", `"analytics"`},
		{"/schemas?database=analytics", `"public"`},
		{"/tables?database=analytics&schema=public", `"events"`},
		{"/columns?database=analytics&schema=public&table=events", `"timestamp"`},
	} {
		recorder := httptest.NewRecorder()
		ds.handleResource(recorder, httptest.NewRequest("GET", tc.req, nil))
		require.Equal(t, 200, recorder.Code, tc.req)
		require.Contains(t, recorder.Body.String(), tc.want, tc.req)
	}
	for _, tc := range []struct {
		method, path string
		status       int
	}{{"POST", "/databases", 405}, {"GET", "/columns", 400}, {"GET", "/unknown", 404}} {
		r := httptest.NewRecorder()
		ds.handleResource(r, httptest.NewRequest(tc.method, tc.path, nil))
		require.Equal(t, tc.status, r.Code)
	}
}

func TestQueueTimeoutDoesNotSubmitOrCancel(t *testing.T) {
	ds := testDS(t, func(w http.ResponseWriter, r *http.Request) { t.Error("queued query must not issue HTTP requests") })
	for i := 0; i < cap(ds.slots); i++ {
		ds.slots <- struct{}{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, _, err := ds.execute(ctx, "SELECT 1")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NotContains(t, err.Error(), "cancellation")
	require.Equal(t, backend.StatusTimeout, errorStatus(err))
}

func TestStatementTimeoutStatus(t *testing.T) {
	ds := testDS(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, envelope("failed", `,"error":{"code":"statement_timeout","message":"timed out"}`))
	})
	_, _, err := ds.execute(context.Background(), "SELECT 1")
	require.Error(t, err)
	require.Equal(t, backend.StatusTimeout, errorStatus(err))
}

func TestParallelQueriesRespectInstanceLimit(t *testing.T) {
	entered := make(chan struct{}, 4)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	ds := testDS(t, func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		<-release
		fmt.Fprint(w, envelope("finished", `,"result_set":{"metadata":{"fields":[{"name":"n","data_type":"int"}],"num_rows":1},"format":"json","rows":[["1"]]}`))
	})
	ds.slots = make(chan struct{}, 2)
	done := make(chan *backend.QueryDataResponse, 1)
	go func() {
		req := &backend.QueryDataRequest{}
		for _, ref := range []string{"A", "B", "C", "D"} {
			req.Queries = append(req.Queries, backend.DataQuery{RefID: ref, JSON: []byte(`{"queryText":"SELECT 1 AS n"}`)})
		}
		response, _ := ds.QueryData(context.Background(), req)
		done <- response
	}()
	defer unblock()
	for i := 0; i < 2; i++ {
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("queries did not start concurrently")
		}
	}
	select {
	case <-entered:
		t.Fatal("instance limit exceeded")
	case <-time.After(30 * time.Millisecond):
	}
	unblock()
	select {
	case result := <-done:
		require.Len(t, result.Responses, 4)
		for _, response := range result.Responses {
			require.NoError(t, response.Error)
		}
	case <-time.After(time.Second):
		t.Fatal("queries did not finish")
	}
}
