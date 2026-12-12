package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	gcs "cloud.google.com/go/storage"
	"google.golang.org/api/option"
)

type uploadTransport func(*http.Request) (*http.Response, error)

func (f uploadTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestUploadPublicFilesV4GeneratedGrader(t *testing.T) {
	for _, mode := range []string{"generated", "tracked", "absent"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			base := filepath.Join(root, "sample", "task")
			write := func(name, body string) {
				t.Helper()
				p := filepath.Join(root, filepath.FromSlash(name))
				if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(body), 0644); err != nil {
					t.Fatal(err)
				}
			}
			git := func(args ...string) {
				t.Helper()
				cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git: %v: %s", err, out)
				}
			}
			git("init", "-q")
			files := map[string]string{
				"common/fastio.h":             "// fast I/O\n",
				"common/random.h":             "// random\n",
				"common/testlib.h":            "// checker library\n",
				"sample/task/task.md":         "task\n",
				"sample/task/info.toml":       "title = 'task'\n",
				"sample/task/checker.cpp":     "// checker\n",
				"sample/task/verifier.cpp":    "// verifier\n",
				"sample/task/sol/correct.cpp": "// reference\n",
				"sample/task/hash.json":       "{}\n",
			}
			if mode != "absent" {
				files["sample/task/grader/io.hpp"] = "// adapter\n"
				files["sample/task/grader/solve.hpp"] = "// declaration\n"
			}
			for name, body := range files {
				write(name, body)
				git("add", name)
			}
			write(".gitignore", "params.h\ngrader.cpp\nscratch.cpp\n")
			write("sample/task/params.h", "// generated parameters\n")
			write("sample/task/grader/scratch.cpp", "must not upload\n")
			if mode != "absent" {
				write("sample/task/grader/grader.cpp", "// generated grader\n")
			}
			if mode == "tracked" {
				git("add", "-f", "sample/task/grader/grader.cpp")
			}
			target, err := NewUploadTarget(base, root)
			if err != nil {
				t.Fatal(err)
			}

			// Exercise the real upload method and GCS serialization without a server or credentials.
			uploads := map[string]string{}
			counts := map[string]int{}
			transport := uploadTransport(func(r *http.Request) (*http.Response, error) {
				defer func() { _ = r.Body.Close() }()
				kind, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
				if err != nil || kind != "multipart/related" {
					return nil, fmt.Errorf("unexpected upload type %q: %v", kind, err)
				}
				parts := multipart.NewReader(r.Body, params["boundary"])
				metadata, err := parts.NextPart()
				if err != nil {
					return nil, err
				}
				var object struct {
					Name string `json:"name"`
				}
				if err := json.NewDecoder(metadata).Decode(&object); err != nil {
					return nil, err
				}
				media, err := parts.NextPart()
				if err != nil {
					return nil, err
				}
				body, err := io.ReadAll(media)
				if err != nil {
					return nil, err
				}
				uploads[object.Name] = string(body)
				counts[object.Name]++
				response, err := json.Marshal(object)
				if err != nil {
					return nil, err
				}
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(response)))}, nil
			})
			client, err := gcs.NewClient(context.Background(), option.WithHTTPClient(&http.Client{Transport: transport}), option.WithoutAuthentication())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = client.Close() }()
			if err := target.UploadPublicFilesV4(Client{client: client, publicBucket: "test-public"}); err != nil {
				t.Fatal(err)
			}
			for name, body := range files {
				var key string
				if strings.HasPrefix(name, "common/") {
					key = target.Problem.v4FilesCommonKey(strings.TrimPrefix(name, "common/"))
				} else {
					key = target.Problem.v4FilesProblemKey(strings.TrimPrefix(name, "sample/task/"))
				}
				if uploads[key] != body || counts[key] != 1 {
					t.Errorf("upload %s: body=%q count=%d", name, uploads[key], counts[key])
				}
			}
			paramsKey := target.Problem.v4FilesProblemKey("params.h")
			if uploads[paramsKey] != "// generated parameters\n" {
				t.Error("generated params.h missing")
			}
			graderKey := target.Problem.v4FilesProblemKey("grader/grader.cpp")
			if mode == "absent" {
				if counts[graderKey] != 0 {
					t.Error("unexpected grader upload")
				}
			} else {
				if uploads[graderKey] != "// generated grader\n" || counts[graderKey] != 1 {
					t.Errorf("grader upload: body=%q count=%d", uploads[graderKey], counts[graderKey])
				}
				write("sample/task/grader/grader.cpp", "// regenerated grader\n")
				next, err := NewUploadTarget(base, root)
				if err != nil {
					t.Fatal(err)
				}
				if next.Problem.OverallVersion == target.Problem.OverallVersion {
					t.Error("grader change did not change public file version")
				}
			}
			if counts[target.Problem.v4FilesProblemKey("grader/scratch.cpp")] != 0 {
				t.Error("unrelated untracked file uploaded")
			}
		})
	}
}
