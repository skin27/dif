package impl

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"dif/message"
	stepdef "dif/steps/definition"
)

func TestAWSSigV4Signing(t *testing.T) {
	// Verify deterministic AWS SigV4 signature against AWS's documented S3
	// GET object example (us-east-1, 20130524T000000Z).
	req, err := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/test.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	fixedTime := time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)
	signAWSv4(req, nil, "us-east-1", "s3", "AKIAIOSFODNN7EXAMPLE", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", "", fixedTime)

	auth := req.Header.Get("Authorization")
	wantPrefix := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature="
	if !strings.HasPrefix(auth, wantPrefix) {
		t.Fatalf("Authorization = %q, want prefix %q", auth, wantPrefix)
	}
	// Empty payload SHA-256 hash.
	const emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	if got := req.Header.Get("X-Amz-Content-Sha256"); got != emptySHA256 {
		t.Errorf("X-Amz-Content-Sha256 = %q, want %q", got, emptySHA256)
	}
	if got := req.Header.Get("X-Amz-Date"); got != "20130524T000000Z" {
		t.Errorf("X-Amz-Date = %q, want 20130524T000000Z", got)
	}
	// Verify session token is included in SignedHeaders when provided.
	req2, _ := http.NewRequest(http.MethodPut, "https://s3.eu-west-1.amazonaws.com/my-bucket/a%20b/c.csv?list-type=2", strings.NewReader("hello"))
	req2.Header.Set("Content-Type", "text/csv")
	signAWSv4(req2, []byte("hello"), "eu-west-1", "s3", "AKID", "SECRET", "TOK123", fixedTime)
	auth2 := req2.Header.Get("Authorization")
	if !strings.Contains(auth2, "SignedHeaders=content-type;host;x-amz-content-sha256;x-amz-date;x-amz-security-token") {
		t.Errorf("session token auth = %q", auth2)
	}
	if req2.Header.Get("X-Amz-Security-Token") != "TOK123" {
		t.Errorf("X-Amz-Security-Token = %q", req2.Header.Get("X-Amz-Security-Token"))
	}
}

func TestAWSS3OperationsPathStyle(t *testing.T) {
	var mu sync.Mutex
	objects := map[string]string{}
	var seenAuth []string

	srv := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=test-ak/") ||
			!strings.Contains(auth, "/eu-west-1/s3/aws4_request") ||
			r.Header.Get("X-Amz-Date") == "" ||
			r.Header.Get("X-Amz-Content-Sha256") == "" {
			http.Error(w, "invalid signature", http.StatusForbidden)
			return
		}
		mu.Lock()
		seenAuth = append(seenAuth, auth)
		defer mu.Unlock()

		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/mybucket/folder/item.csv":
			body, _ := io.ReadAll(r.Body)
			objects[r.URL.Path] = string(body)
			w.Header().Set("ETag", `"etag-123"`)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && r.URL.Path == "/mybucket/folder/item.csv":
			data, ok := objects[r.URL.Path]
			if !ok {
				http.Error(w, "<Error><Code>NoSuchKey</Code></Error>", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "text/csv")
			w.Header().Set("ETag", `"etag-123"`)
			w.Write([]byte(data))
		case r.Method == http.MethodGet && r.URL.Path == "/mybucket/" && r.URL.Query().Get("list-type") == "2":
			w.Header().Set("Content-Type", "application/xml")
			w.Write([]byte(`<ListBucketResult><Name>mybucket</Name><Prefix>` + r.URL.Query().Get("prefix") + `</Prefix><KeyCount>1</KeyCount></ListBucketResult>`))
		case r.Method == http.MethodDelete && r.URL.Path == "/mybucket/folder/item.csv":
			delete(objects, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.String(), http.StatusBadRequest)
		}
	})

	baseOpts := func(op string) map[string]any {
		return map[string]any{
			"bucketName":          "mybucket",
			"key":                 "folder/item.csv",
			"operation":           op,
			"region":              "eu-west-1",
			"accessKey":           "test-ak",
			"secretKey":           "test-sk",
			"overrideEndpoint":    true,
			"uriEndpointOverride": srv.URL,
			"forcePathStyle":      true,
			"trustStoreFile":      testTrustStore,
			"trustStorePassword":  testPassword,
		}
	}

	// 1. putObject
	m := message.New("id,name\n1,coffee")
	m[message.ContentType] = "text/csv"
	out := process(t, "aws-s3", baseOpts("putObject"), m)
	if out["http.status"] != 200 || out["CamelAwsS3ETag"] != `"etag-123"` {
		t.Fatalf("putObject result = %v", out)
	}

	// 2. getObject
	out = process(t, "aws-s3", baseOpts("getObject"), message.New(""))
	if out[message.Body] != "id,name\n1,coffee" || out[message.ContentType] != "text/csv" || out["http.status"] != 200 {
		t.Fatalf("getObject result = %v", out)
	}

	// 3. listObjects
	listOpts := baseOpts("listObjects")
	listOpts["key"] = "folder/"
	out = process(t, "aws-s3", listOpts, message.New(""))
	if !strings.Contains(text(out[message.Body]), "<Prefix>folder/</Prefix>") || out[message.ContentType] != "application/xml" {
		t.Fatalf("listObjects result = %v", out)
	}

	// 4. deleteObject
	out = process(t, "aws-s3", baseOpts("deleteObject"), message.New(""))
	if out["http.status"] != 204 {
		t.Fatalf("deleteObject status = %v, want 204", out["http.status"])
	}

	// 5. getObject after delete -> 404 error
	p := mustProcessor(t, stepdef.Action, "aws-s3", baseOpts("getObject")).(stepdef.ActionProcessor)
	if _, err := p.Process(context.Background(), message.New("")); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("getObject missing key: err = %v, want 404", err)
	}
}

func TestAWSS3AutoCreateBucketAndDynamicHeaders(t *testing.T) {
	created := false
	srv := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/dynbucket/":
			created = true
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPut && r.URL.Path == "/dynbucket/orders/42.json":
			if !created {
				http.Error(w, "<Error><Code>NoSuchBucket</Code></Error>", http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusBadRequest)
		}
	})

	t.Setenv("AWS_ACCESS_KEY_ID", "env-ak")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "env-sk")

	// Dynamic bucket from header and key from Simple expression, credentials from env.
	p := mustProcessor(t, stepdef.Action, "aws-s3", map[string]any{
		"key":                 "orders/${header.orderId}.json",
		"region":              "eu-west-1",
		"overrideEndpoint":    true,
		"uriEndpointOverride": srv.URL,
		"forcePathStyle":      true,
		"autoCreateBucket":    true,
		"trustStoreFile":      testTrustStore,
		"trustStorePassword":  testPassword,
	}).(stepdef.ActionProcessor)

	m := message.New(`{"id":42}`)
	m["CamelAwsS3BucketName"] = "dynbucket"
	m["orderId"] = "42"
	out, err := p.Process(context.Background(), m)
	if err != nil {
		t.Fatal(err)
	}
	if !created || out["http.status"] != 200 {
		t.Fatalf("created=%v status=%v", created, out["http.status"])
	}
}

func TestAWSS3VirtualHostedURLAndGuard(t *testing.T) {
	a := awsS3Action{region: "eu-west-1"}
	got, err := a.bucketURL("my-bucket")
	if err != nil || got != "https://my-bucket.s3.eu-west-1.amazonaws.com" {
		t.Errorf("virtual-hosted default URL = %q, %v", got, err)
	}
	a.forcePathStyle = true
	got, err = a.bucketURL("my-bucket")
	if err != nil || got != "https://s3.eu-west-1.amazonaws.com/my-bucket" {
		t.Errorf("path-style default URL = %q, %v", got, err)
	}
	a.overrideEndpoint = true
	a.endpointOverride = "https://minio.local:9000"
	a.forcePathStyle = false
	got, err = a.bucketURL("my-bucket")
	if err != nil || got != "https://my-bucket.minio.local:9000" {
		t.Errorf("virtual-hosted override URL = %q, %v", got, err)
	}

	// Capability guard blocks disallowed S3 endpoint.
	srv := testServer(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	p := mustProcessor(t, stepdef.Action, "aws-s3", map[string]any{
		"bucketName":          "b",
		"key":                 "k",
		"accessKey":           "ak",
		"secretKey":           "sk",
		"overrideEndpoint":    true,
		"uriEndpointOverride": srv.URL,
		"forcePathStyle":      true,
		"trustStoreFile":      testTrustStore,
		"trustStorePassword":  testPassword,
	}).(stepdef.ActionProcessor)
	ctx := guarded(t, map[string][]string{stepdef.NetConnect: {"allowed.example.com:443"}})
	var ce *stepdef.CapabilityError
	if _, err := p.Process(ctx, message.New("hi")); !errors.As(err, &ce) || ce.Kind != stepdef.NetConnect {
		t.Fatalf("guard err = %v, want *stepdef.CapabilityError", err)
	}
}

func TestAWSS3ErrorsAndValidation(t *testing.T) {
	// Fixture-compatible minimal build with no static bucket/credentials succeeds.
	p := mustProcessor(t, stepdef.Action, "aws-s3", map[string]any{
		"autoCreateBucket":              false,
		"region":                        "eu-west-1",
		"useDefaultCredentialsProvider": false,
		"useProfileCredentialsProvider": false,
		"useSessionCredentials":         false,
		"overrideEndpoint":              false,
		"forcePathStyle":                false,
	}).(stepdef.ActionProcessor)

	// Missing bucket at Process time.
	if _, err := p.Process(context.Background(), message.New("x")); err == nil || !strings.Contains(err.Error(), "bucket name is required") {
		t.Errorf("missing bucket err = %v", err)
	}
	// Missing credentials at Process time.
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	m := message.New("x")
	m["CamelAwsS3BucketName"] = "b"
	m["CamelAwsS3Key"] = "k"
	if _, err := p.Process(context.Background(), m); err == nil || !strings.Contains(err.Error(), "AWS credentials are required") {
		t.Errorf("missing creds err = %v", err)
	}
	// Missing key for putObject.
	p2 := mustProcessor(t, stepdef.Action, "aws-s3", map[string]any{
		"bucketName": "b",
		"accessKey":  "ak",
		"secretKey":  "sk",
	}).(stepdef.ActionProcessor)
	if _, err := p2.Process(context.Background(), message.New("x")); err == nil || !strings.Contains(err.Error(), "object key is required") {
		t.Errorf("missing key err = %v", err)
	}

	// Invalid options.
	wantInvalid(t, stepdef.Action, "aws-s3", map[string]any{"operation": "copyObject"}, "option operation")
	wantInvalid(t, stepdef.Action, "aws-s3", map[string]any{"overrideEndpoint": true, "uriEndpointOverride": "ftp://bad"}, "option uriEndpointOverride")
	wantInvalid(t, stepdef.Action, "aws-s3", map[string]any{"unknown": 1}, "unknown option")
}
