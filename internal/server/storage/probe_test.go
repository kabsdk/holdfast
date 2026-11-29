package storage

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
)

// fakeS3 answers the contract test's calls as a bucket with versioning on, a lifecycle rule, and the two keys of
// docs/storage.md: the gateway key writes and reads under repos/ and deletes under locks/ only; the maintenance key
// may do everything but change the bucket's settings. No key may delete a version. withIDs says whether an upload
// answers with a version ID.
type fakeS3 struct {
	mu      sync.Mutex
	withIDs bool
	objects map[string][]byte
	n       int
}

var credential = regexp.MustCompile(`Credential=([^/]+)/`)

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := ""
	if m := credential.FindStringSubmatch(r.Header.Get("Authorization")); m != nil {
		key = m[1]
	}
	denied := func() {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `<Error><Code>AccessDenied</Code><Message>denied</Message></Error>`)
	}
	q := r.URL.Query()
	obj := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/"), "holdfast")
	obj = strings.TrimPrefix(obj, "/")
	switch {
	case obj == "" && q.Has("versioning") && r.Method == http.MethodGet:
		fmt.Fprint(w, `<VersioningConfiguration><Status>Enabled</Status></VersioningConfiguration>`)
	case obj == "" && q.Has("versioning"):
		denied() // no key may change the bucket's settings
	case obj == "" && q.Has("lifecycle"):
		fmt.Fprint(w, `<LifecycleConfiguration><Rule><ID>old</ID><Status>Enabled</Status><Filter><Prefix></Prefix></Filter>`+
			`<NoncurrentVersionExpiration><NoncurrentDays>30</NoncurrentDays></NoncurrentVersionExpiration></Rule></LifecycleConfiguration>`)
	case obj == "" && q.Has("object-lock"):
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `<Error><Code>ObjectLockConfigurationNotFoundError</Code></Error>`)
	case obj == "" && r.Method == http.MethodGet:
		fmt.Fprint(w, `<ListBucketResult><Name>holdfast</Name><IsTruncated>false</IsTruncated></ListBucketResult>`)
	case r.Method == http.MethodPut:
		if key == "GATEWAY" && !strings.HasPrefix(obj, "repos/") {
			denied()
			return
		}
		b, _ := io.ReadAll(r.Body)
		f.objects[obj] = b
		f.n++
		if f.withIDs {
			w.Header().Set("x-amz-version-id", fmt.Sprintf("v%d", f.n))
		}
		w.Header().Set("ETag", `"0"`)
	case r.Method == http.MethodGet:
		b, ok := f.objects[obj]
		if !ok || (key == "GATEWAY" && !strings.HasPrefix(obj, "repos/")) {
			denied()
			return
		}
		w.Header().Set("ETag", `"0"`)
		w.Header().Set("Last-Modified", "Sun, 29 Nov 2026 12:00:00 GMT")
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Length", fmt.Sprint(len(b)))
		_, _ = w.Write(b)
	case r.Method == http.MethodDelete:
		if q.Has("versionId") || (key == "GATEWAY" && !strings.Contains(obj, "/locks/")) {
			denied()
			return
		}
		delete(f.objects, obj)
		w.WriteHeader(http.StatusNoContent)
	default:
		denied()
	}
}

// A version test that cannot be tried fails (decision 061): with versioning on but no version ID on an upload, the
// gateway key's and the maintenance key's version deletes are untested, so B006 and B009 fail. With version IDs, the
// same bucket passes.
func TestProbeFailsAVersionTestItCannotTry(t *testing.T) {
	for _, withIDs := range []bool{true, false} {
		f := &fakeS3{withIDs: withIDs, objects: map[string][]byte{}}
		srv := httptest.NewServer(f)
		p := S3Prober{Location: Location{Endpoint: srv.URL, Bucket: "holdfast", Region: "us-east-1"}, Maint: Key{AccessKeyID: "MAINT", SecretAccessKey: "m"}}
		host := Key{AccessKeyID: "GATEWAY", SecretAccessKey: "g"}
		ctx := context.Background()
		rep := p.Probe(ctx, "web01.example.com", host)
		for _, x := range rep.Findings {
			t.Log(x.Code, x.Message)
		}
		got := slices.Compact(slices.Sorted(slices.Values(rep.Codes())))
		gotM := p.ProbeMaintenance(ctx).Codes()
		srv.Close()
		if withIDs {
			if len(got) != 0 || len(gotM) != 0 {
				t.Fatalf("a bucket that keeps the contract: %v, off-site %v", got, gotM)
			}
			continue
		}
		if !slices.Equal(got, []string{CodeHostVersionDelete, CodeMaintVersionDel}) || !slices.Equal(gotM, []string{CodeMaintVersionDel}) {
			t.Fatalf("uploads without a version ID: %v, off-site %v; want B006 and B009, off-site B009", got, gotM)
		}
	}
}
