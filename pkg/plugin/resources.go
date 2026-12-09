package plugin

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/grafana/grafana-plugin-sdk-go/backend"
	"github.com/grafana/grafana-plugin-sdk-go/backend/httpclient"
	"github.com/grafana/grafana-plugin-sdk-go/backend/resource/httpadapter"
	scopedb "github.com/scopedb/goscopedb"
)

func (d *Datasource) CallResource(ctx context.Context, req *backend.CallResourceRequest, sender backend.CallResourceResponseSender) error {
	return httpadapter.New(http.HandlerFunc(d.handleResource)).CallResource(ctx, req, sender)
}

type catalogItem struct {
	Name    string  `json:"name"`
	Comment *string `json:"comment,omitempty"`
}

type catalogColumn struct {
	Name     string           `json:"name"`
	DataType scopedb.DataType `json:"data_type"`
	Comment  *string          `json:"comment,omitempty"`
}

func (d *Datasource) handleResource(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	fail := func(status int, message string) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": message})
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		fail(405, "Catalog resources accept GET only")
		return
	}
	if d.configErr != nil {
		fail(400, d.safeError(d.configErr))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), d.timeout)
	defer cancel()
	ctx = httpclient.WithResponseLimit(ctx, 4<<20)
	select {
	case d.slots <- struct{}{}:
		defer func() { <-d.slots }()
	case <-ctx.Done():
		fail(int(errorStatus(ctx.Err())), d.safeError(ctx.Err()))
		return
	}
	params := r.URL.Query()
	database, schema, table := params.Get("database"), params.Get("schema"), params.Get("table")
	path := strings.Trim(r.URL.Path, "/")
	if (path == "schemas" || path == "tables" || path == "columns") && database == "" {
		fail(400, "database is required")
		return
	}
	if (path == "tables" || path == "columns") && schema == "" {
		fail(400, "schema is required")
		return
	}
	if path == "columns" && table == "" {
		fail(400, "table is required")
		return
	}
	var result any
	var err error
	switch path {
	case "databases":
		var snap scopedb.CatalogSnapshot[*scopedb.CatalogDocument]
		snap, err = d.client.Catalog().Get(ctx)
		if err == nil {
			items := make([]catalogItem, 0)
			if snap.Definition != nil {
				items = make([]catalogItem, 0, len(snap.Definition.Databases))
				for _, db := range snap.Definition.Databases {
					items = append(items, catalogItem{Name: db.Name, Comment: db.Comment})
				}
			}
			result = map[string]any{"items": items}
		}
	case "schemas":
		var snap scopedb.CatalogSnapshot[*scopedb.CatalogDatabase]
		snap, err = d.client.Catalog().Database(database).Get(ctx)
		if err == nil {
			items := make([]catalogItem, 0)
			if snap.Definition != nil {
				items = make([]catalogItem, 0, len(snap.Definition.Schemas))
				for _, sc := range snap.Definition.Schemas {
					items = append(items, catalogItem{Name: sc.Name, Comment: sc.Comment})
				}
			}
			result = map[string]any{"items": items}
		}
	case "tables":
		var snap scopedb.CatalogSnapshot[*scopedb.CatalogSchema]
		snap, err = d.client.Catalog().Schema(database, schema).Get(ctx)
		if err == nil {
			items := make([]catalogItem, 0)
			if snap.Definition != nil {
				items = make([]catalogItem, 0, len(snap.Definition.Tables))
				for _, tbl := range snap.Definition.Tables {
					items = append(items, catalogItem{Name: tbl.Name, Comment: tbl.Comment})
				}
			}
			result = map[string]any{"items": items}
		}
	case "columns":
		var snap scopedb.CatalogSnapshot[*scopedb.CatalogTable]
		snap, err = d.client.Catalog().Table(database, schema, table).Get(ctx)
		if err == nil {
			cols := make([]catalogColumn, 0)
			if snap.Definition != nil {
				cols = make([]catalogColumn, 0, len(snap.Definition.Columns))
				for _, col := range snap.Definition.Columns {
					cols = append(cols, catalogColumn{Name: col.Name, DataType: col.DataType, Comment: col.Comment})
				}
			}
			result = map[string]any{"columns": cols}
		}
	default:
		fail(404, "Unknown catalog resource")
		return
	}
	if err != nil {
		fail(int(errorStatus(err)), d.safeError(err))
		return
	}
	_ = json.NewEncoder(w).Encode(result)
}
