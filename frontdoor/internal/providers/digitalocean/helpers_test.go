package digitalocean

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// fakeDO is an in-memory stand-in for the DO API covering the endpoints the
// frontdoor controller uses. Tests share it across client and dns suites.
type fakeDO struct {
	mu       sync.Mutex
	records  map[int]Record
	nextID   int
	droplets []droplet
	perPage  int // pagination chunk size; <= 0 means serve everything at once

	posts, puts, deletes int
	actions              []string
	server               *httptest.Server
}

func newFakeDO(t *testing.T) *fakeDO {
	t.Helper()
	f := &fakeDO{records: map[int]Record{}, nextID: 100}

	mux := http.NewServeMux()

	mux.HandleFunc("GET /v2/droplets", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		name := r.URL.Query().Get("name")
		var out dropletListResponse
		for _, d := range f.droplets {
			if name == "" || strings.Contains(d.Name, name) {
				out.Droplets = append(out.Droplets, d)
			}
		}
		writeJSON(w, http.StatusOK, out)
	})

	mux.HandleFunc("GET /v2/droplets/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		id, _ := strconv.Atoi(r.PathValue("id"))
		for _, d := range f.droplets {
			if d.ID == id {
				writeJSON(w, http.StatusOK, dropletResponse{Droplet: d})
				return
			}
		}
		writeError(w, http.StatusNotFound, "not found")
	})

	mux.HandleFunc("GET /v2/domains/{zone}/records", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		all := make([]Record, 0, len(f.records))
		for _, rec := range f.records {
			all = append(all, rec)
		}
		f.mu.Unlock()
		sort.Slice(all, func(i, j int) bool { return all[i].ID < all[j].ID })

		perPage := f.perPage
		if perPage <= 0 {
			perPage = 200
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if page < 1 {
			page = 1
		}
		start := (page - 1) * perPage
		if start > len(all) {
			start = len(all)
		}
		end := min(start+perPage, len(all))

		resp := recordListResponse{Records: all[start:end]}
		if end < len(all) {
			resp.Links.Pages.Next = fmt.Sprintf("/v2/domains/%s/records?page=%d&per_page=%d",
				r.PathValue("zone"), page+1, perPage)
		}
		writeJSON(w, http.StatusOK, resp)
	})

	mux.HandleFunc("POST /v2/domains/{zone}/records", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		var spec RecordSpec
		if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		f.posts++
		rec := Record{ID: f.nextID, Type: spec.Type, Name: spec.Name, Data: spec.Data, TTL: spec.TTL}
		f.nextID++
		f.records[rec.ID] = rec
		writeJSON(w, http.StatusCreated, struct {
			Record Record `json:"domain_record"`
		}{rec})
	})

	mux.HandleFunc("PUT /v2/domains/{zone}/records/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		id, _ := strconv.Atoi(r.PathValue("id"))
		existing, ok := f.records[id]
		if !ok {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		var spec RecordSpec
		if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		f.puts++
		existing.Type, existing.Name, existing.Data, existing.TTL = spec.Type, spec.Name, spec.Data, spec.TTL
		f.records[id] = existing
		writeJSON(w, http.StatusOK, struct {
			Record Record `json:"domain_record"`
		}{existing})
	})

	mux.HandleFunc("DELETE /v2/domains/{zone}/records/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		id, _ := strconv.Atoi(r.PathValue("id"))
		if _, ok := f.records[id]; !ok {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		f.deletes++
		delete(f.records, id)
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("POST /v2/droplets/{id}/actions", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		id, _ := strconv.Atoi(r.PathValue("id"))
		var body struct {
			Type string `json:"type"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		for i := range f.droplets {
			if f.droplets[i].ID == id {
				switch body.Type {
				case DropletActionPowerOff:
					f.droplets[i].Status = "off"
				case DropletActionPowerOn:
					f.droplets[i].Status = "active"
				default:
					writeError(w, http.StatusUnprocessableEntity, "invalid action "+body.Type)
					return
				}
				f.actions = append(f.actions, body.Type)
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		writeError(w, http.StatusNotFound, "not found")
	})

	mux.HandleFunc("DELETE /v2/droplets/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		id, _ := strconv.Atoi(r.PathValue("id"))
		for i, d := range f.droplets {
			if d.ID == id {
				f.droplets = append(f.droplets[:i], f.droplets[i+1:]...)
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		writeError(w, http.StatusNotFound, "not found")
	})

	f.server = httptest.NewServer(mux)
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeDO) client(t *testing.T) *Client {
	t.Helper()
	c, err := NewClient("test-token", f.server.URL)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return c
}

// seed inserts a record directly, bypassing the API (simulates pre-existing
// state such as the hand-created arrakis A record).
func (f *fakeDO) seed(t *testing.T, rec Record) Record {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	rec.ID = f.nextID
	f.nextID++
	f.records[rec.ID] = rec
	return rec
}

// snapshot returns all records sorted by ID for assertions.
func (f *fakeDO) snapshot(t *testing.T) []Record {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Record, 0, len(f.records))
	for _, rec := range f.records {
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (f *fakeDO) seedDroplet(id int, name, publicIP string) {
	f.seedDropletWithStatus(id, name, publicIP, "active")
}

func (f *fakeDO) seedDropletWithStatus(id int, name, publicIP, status string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d := droplet{ID: id, Name: name, Status: status}
	d.Networks.V4 = append(d.Networks.V4, struct {
		Type      string `json:"type"`
		IPAddress string `json:"ip_address"`
	}{Type: "public", IPAddress: publicIP})
	f.droplets = append(f.droplets, d)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"message": message})
}

// find assists assertions.
func find(records []Record, typ, name string) *Record {
	for i := range records {
		if records[i].Type == typ && records[i].Name == name {
			return &records[i]
		}
	}
	return nil
}
