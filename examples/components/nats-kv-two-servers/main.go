// nats-kv-two-servers: one Go component, two NATS servers, one KV bucket on
// each.
//
// The component imports wasmcloud:nats/kv twice, under the `(implements ..)`
// labels `east` and `west`. The host group's operator gives each label its
// own `servers` connection string, so the same bucket name reaches a
// different NATS server depending on the label. Nothing in this code knows
// either address. See deploy/values.wasmcloud.yaml.
//
//	GET    /                          usage
//	PUT    /kv/{server}/{key}         store the request body on one server
//	GET    /kv/{server}/{key}         read a key from one server
//	DELETE /kv/{server}/{key}         delete a key on one server
//	GET    /kv/{key}                  the same key on every server, side by side
//	POST   /copy/{from}/{to}/{key}    read a key on one server, write it to the other
//	GET    /status                    bucket status and keys on every server
//
// {server} is a label: `east` or `west`.
package main

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"go.bytecodealliance.org/wasi/wasihttp"
	"go.bytecodealliance.org/wasi/wasilog"
	"go.wasmcloud.dev/component/nats"
)

const (
	// The same bucket name on both servers. Which server a request reaches is
	// decided by the label alone. Each binding must grant it in bucket-allow.
	bucketName = "demo-kv"

	maxValueBytes = 64 << 10
)

func init() {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", usage)
	mux.HandleFunc("PUT /kv/{server}/{key}", put)
	mux.HandleFunc("GET /kv/{server}/{key}", get)
	mux.HandleFunc("DELETE /kv/{server}/{key}", del)
	mux.HandleFunc("GET /kv/{key}", getEverywhere)
	mux.HandleFunc("POST /copy/{from}/{to}/{key}", copyKey)
	mux.HandleFunc("GET /status", status)
	wasihttp.Handle(mux)
}

func main() {}

func logger() *slog.Logger { return wasilog.ContextLogger("nats-kv-two-servers") }

func usage(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("content-type", "text/plain")
	io.WriteString(w, "bucket "+bucketName+" on servers: east, west\n\n"+
		"PUT    /kv/{server}/{key}        store the body on one server\n"+
		"GET    /kv/{server}/{key}        read a key from one server\n"+
		"DELETE /kv/{server}/{key}        delete a key on one server\n"+
		"GET    /kv/{key}                 the key on every server\n"+
		"POST   /copy/{from}/{to}/{key}   copy a key between servers\n"+
		"GET    /status                   bucket status on every server\n")
}

// withBucket resolves {server} (or another path value) to a store, opens the
// bucket through it, and closes it afterwards.
func withBucket(w http.ResponseWriter, r *http.Request, pathKey string, fn func(store, Bucket)) {
	s, ok := stores[r.PathValue(pathKey)]
	if !ok {
		http.Error(w, "unknown server "+r.PathValue(pathKey)+": want one of "+serverList(), http.StatusNotFound)
		return
	}
	b, err := s.open(bucketName)
	if err != nil {
		writeNatsError(w, s.label, "open bucket", err)
		return
	}
	defer b.Close()
	fn(s, b)
}

func put(w http.ResponseWriter, r *http.Request) {
	value, err := io.ReadAll(io.LimitReader(r.Body, maxValueBytes+1))
	if err != nil {
		http.Error(w, "reading body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if len(value) > maxValueBytes {
		http.Error(w, "value too large", http.StatusRequestEntityTooLarge)
		return
	}
	withBucket(w, r, "server", func(s store, b Bucket) {
		key := r.PathValue("key")
		rev, err := b.Put(key, value)
		if err != nil {
			writeNatsError(w, s.label, "put", err)
			return
		}
		logger().Info("put", "server", s.label, "bucket", bucketName, "key", key, "revision", rev)
		writeJSON(w, http.StatusOK, map[string]any{
			"server": s.label, "bucket": bucketName, "key": key, "revision": rev,
		})
	})
}

func get(w http.ResponseWriter, r *http.Request) {
	withBucket(w, r, "server", func(s store, b Bucket) {
		e, err := b.Get(r.PathValue("key"))
		if err != nil {
			writeNatsError(w, s.label, "get", err)
			return
		}
		writeJSON(w, http.StatusOK, entryJSON(s.label, e))
	})
}

func del(w http.ResponseWriter, r *http.Request) {
	withBucket(w, r, "server", func(s store, b Bucket) {
		key := r.PathValue("key")
		if err := b.Delete(key); err != nil {
			writeNatsError(w, s.label, "delete", err)
			return
		}
		logger().Info("delete", "server", s.label, "bucket", bucketName, "key", key)
		w.WriteHeader(http.StatusNoContent)
	})
}

// getEverywhere reads one key through every binding. A key written to `east`
// only shows up under `east`: the servers share nothing but the bucket name.
func getEverywhere(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	out := map[string]any{}
	for _, label := range sortedLabels() {
		out[label] = readOne(stores[label], key)
	}
	writeJSON(w, http.StatusOK, out)
}

func readOne(s store, key string) any {
	b, err := s.open(bucketName)
	if err != nil {
		return map[string]string{"error": err.Error()}
	}
	defer b.Close()
	e, err := b.Get(key)
	if errors.Is(err, nats.ErrKeyNotFound) {
		return nil
	}
	if err != nil {
		return map[string]string{"error": err.Error()}
	}
	return entryJSON(s.label, e)
}

// copyKey is the one thing a single binding cannot do: read from one server
// and write to another inside the same request.
func copyKey(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	withBucket(w, r, "from", func(from store, src Bucket) {
		withBucket(w, r, "to", func(to store, dst Bucket) {
			if from.label == to.label {
				http.Error(w, "from and to are the same server", http.StatusBadRequest)
				return
			}
			e, err := src.Get(key)
			if err != nil {
				writeNatsError(w, from.label, "get", err)
				return
			}
			rev, err := dst.Put(key, e.Value)
			if err != nil {
				writeNatsError(w, to.label, "put", err)
				return
			}
			logger().Info("copied", "key", key, "from", from.label, "to", to.label,
				"from_revision", e.Revision, "to_revision", rev)
			writeJSON(w, http.StatusOK, map[string]any{
				"key":           key,
				"from":          from.label,
				"from_revision": e.Revision,
				"to":            to.label,
				"to_revision":   rev,
			})
		})
	})
}

func status(w http.ResponseWriter, _ *http.Request) {
	out := map[string]any{}
	for _, label := range sortedLabels() {
		out[label] = statusOne(stores[label])
	}
	writeJSON(w, http.StatusOK, out)
}

func statusOne(s store) any {
	b, err := s.open(bucketName)
	if err != nil {
		return map[string]string{"error": err.Error()}
	}
	defer b.Close()
	st, err := b.Status()
	if err != nil {
		return map[string]string{"error": err.Error()}
	}
	keys, err := b.Keys(">")
	if err != nil {
		return map[string]string{"error": err.Error()}
	}
	slices.Sort(keys.Keys)
	return map[string]any{
		"bucket":         st.Bucket,
		"values":         st.Values,
		"bytes":          st.Bytes,
		"history":        st.History,
		"keys":           keys.Keys,
		"keys_truncated": keys.Truncated,
	}
}

func entryJSON(label string, e nats.Entry) map[string]any {
	return map[string]any{
		"server":     label,
		"key":        e.Key,
		"value":      string(e.Value),
		"revision":   e.Revision,
		"created_at": e.CreatedAt.Format(time.RFC3339Nano),
	}
}

// writeNatsError maps the SDK's typed errors onto HTTP statuses, naming the
// binding. A grant denial is the one most worth telling apart: without it,
// it looks exactly like that server being down.
func writeNatsError(w http.ResponseWriter, label, op string, err error) {
	code := http.StatusBadGateway
	var (
		denied   *nats.DeniedError
		notFound *nats.NotFoundError
	)
	switch {
	case errors.Is(err, nats.ErrKeyNotFound), errors.As(err, &notFound):
		code = http.StatusNotFound
	case errors.As(err, &denied):
		code = http.StatusForbidden
	}
	if code >= 500 {
		logger().Error(op+" failed", "server", label, "err", err)
	}
	http.Error(w, label+": "+op+": "+err.Error(), code)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("content-type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func sortedLabels() []string {
	labels := make([]string, 0, len(stores))
	for l := range stores {
		labels = append(labels, l)
	}
	slices.Sort(labels)
	return labels
}

func serverList() string {
	out := ""
	for i, l := range sortedLabels() {
		if i > 0 {
			out += ", "
		}
		out += l
	}
	return out
}
