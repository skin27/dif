package impl

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"dif/message"
	stepdef "dif/steps/definition"
)

// awsS3Action performs S3 object operations (putObject, getObject,
// deleteObject, listObjects) over HTTPS using AWS Signature Version 4.
type awsS3Action struct {
	bucket           string
	key              string
	dynamicKey       *expression
	operation        string
	region           string
	accessKey        string
	secretKey        string
	sessionToken     string
	overrideEndpoint bool
	endpointOverride string
	forcePathStyle   bool
	autoCreateBucket bool
	client           *http.Client
	now              func() time.Time // overridable in tests
}

func newAWSS3Action(_ string, p stepdef.Params) (stepdef.Processor, error) {
	bucket := strings.TrimSpace(optString(p, "bucketName"))
	if bucket == "" {
		bucket = strings.TrimSpace(strings.TrimPrefix(optString(p, "path"), "/"))
	}
	override := p["overrideEndpoint"].(bool)
	endpoint := strings.TrimSpace(optString(p, "uriEndpointOverride"))
	if override && endpoint != "" {
		u, err := url.Parse(endpoint)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("option uriEndpointOverride: want http(s)://host[:port], got %q", endpoint)
		}
	}
	client, err := httpsClient(p)
	if err != nil {
		return nil, err
	}
	a := awsS3Action{
		bucket:           bucket,
		key:              optString(p, "key"),
		operation:        p["operation"].(string),
		region:           strings.TrimSpace(p["region"].(string)),
		accessKey:        optString(p, "accessKey"),
		secretKey:        optString(p, "secretKey"),
		sessionToken:     optString(p, "sessionToken"),
		overrideEndpoint: override,
		endpointOverride: strings.TrimRight(endpoint, "/"),
		forcePathStyle:   p["forcePathStyle"].(bool),
		autoCreateBucket: p["autoCreateBucket"].(bool),
		client:           client,
		now:              time.Now,
	}
	if a.region == "" {
		a.region = "us-east-1"
	}
	if strings.Contains(a.key, "${") {
		x, err := compileExpressionIn(flowOf(p), "simple", a.key)
		if err != nil {
			return nil, fmt.Errorf("option key: %w", err)
		}
		a.dynamicKey = &x
	}
	return a, nil
}

func (a awsS3Action) resolveCredentials() (accessKey, secretKey, sessionToken string, err error) {
	accessKey = a.accessKey
	if accessKey == "" {
		if v, _, e := environmentSecret("AWS_ACCESS_KEY_ID"); e != nil {
			return "", "", "", e
		} else {
			accessKey = v
		}
	}
	secretKey = a.secretKey
	if secretKey == "" {
		if v, _, e := environmentSecret("AWS_SECRET_ACCESS_KEY"); e != nil {
			return "", "", "", e
		} else {
			secretKey = v
		}
	}
	sessionToken = a.sessionToken
	if sessionToken == "" {
		if v, _, e := environmentSecret("AWS_SESSION_TOKEN"); e != nil {
			return "", "", "", e
		} else {
			sessionToken = v
		}
	}
	if accessKey == "" || secretKey == "" {
		return "", "", "", fmt.Errorf("AWS credentials are required: set accessKey/secretKey or AWS_ACCESS_KEY_ID/AWS_SECRET_ACCESS_KEY")
	}
	return accessKey, secretKey, sessionToken, nil
}

func (a awsS3Action) resolveBucket(m message.Message) (string, error) {
	bucket := a.bucket
	if bucket == "" {
		if h, ok := m["CamelAwsS3BucketName"].(string); ok {
			bucket = strings.TrimSpace(h)
		}
	}
	if bucket == "" {
		return "", fmt.Errorf("bucket name is required: set bucketName, URI path, or header CamelAwsS3BucketName")
	}
	return bucket, nil
}

func (a awsS3Action) resolveKey(ctx context.Context, m message.Message) (string, error) {
	key := a.key
	if a.dynamicKey != nil {
		v, err := a.dynamicKey.eval(m, ctx)
		if err != nil {
			return "", err
		}
		key = v
	}
	key = strings.TrimPrefix(strings.TrimSpace(key), "/")
	if key == "" {
		if h, ok := m["CamelAwsS3Key"].(string); ok && strings.TrimSpace(h) != "" {
			key = strings.TrimPrefix(strings.TrimSpace(h), "/")
		} else if h, ok := m[FileName].(string); ok && strings.TrimSpace(h) != "" {
			key = strings.TrimPrefix(strings.TrimSpace(h), "/")
		}
	}
	return key, nil
}

// bucketURL builds the base URL for the target bucket, honoring
// overrideEndpoint and forcePathStyle.
func (a awsS3Action) bucketURL(bucket string) (string, error) {
	if a.overrideEndpoint && a.endpointOverride != "" {
		u, err := url.Parse(a.endpointOverride)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return "", fmt.Errorf("invalid uriEndpointOverride %q", a.endpointOverride)
		}
		if a.forcePathStyle {
			return strings.TrimRight(u.String(), "/") + "/" + awsURIEncode(bucket, true), nil
		}
		u.Host = bucket + "." + u.Host
		return strings.TrimRight(u.String(), "/"), nil
	}
	if a.forcePathStyle {
		return fmt.Sprintf("https://s3.%s.amazonaws.com/%s", a.region, awsURIEncode(bucket, true)), nil
	}
	return fmt.Sprintf("https://%s.s3.%s.amazonaws.com", bucket, a.region), nil
}

// Stop closes the idle connections of the step's client, when its flow stops.
func (a awsS3Action) Stop(context.Context) error { return closeIdle(a.client) }

func (a awsS3Action) Process(ctx context.Context, m message.Message) (message.Message, error) {
	bucket, err := a.resolveBucket(m)
	if err != nil {
		return nil, err
	}
	accessKey, secretKey, sessionToken, err := a.resolveCredentials()
	if err != nil {
		return nil, err
	}
	key, err := a.resolveKey(ctx, m)
	if err != nil {
		return nil, err
	}
	if a.operation != "listObjects" && key == "" {
		return nil, fmt.Errorf("object key is required for %s: set key or header CamelAwsS3Key", a.operation)
	}
	baseURL, err := a.bucketURL(bucket)
	if err != nil {
		return nil, err
	}

	var method, targetURL, contentType string
	var payload []byte
	switch a.operation {
	case "putObject":
		method = http.MethodPut
		targetURL = baseURL + "/" + awsURIEncode(key, false)
		payload = bytesOf(m[message.Body])
		if ct, _ := m[message.ContentType].(string); ct != "" {
			contentType = ct
		} else {
			contentType = "application/octet-stream"
		}
	case "getObject":
		method = http.MethodGet
		targetURL = baseURL + "/" + awsURIEncode(key, false)
	case "deleteObject":
		method = http.MethodDelete
		targetURL = baseURL + "/" + awsURIEncode(key, false)
	case "listObjects":
		method = http.MethodGet
		q := url.Values{}
		q.Set("list-type", "2")
		if key != "" {
			q.Set("prefix", key)
		}
		targetURL = baseURL + "/?" + q.Encode()
	default:
		return nil, fmt.Errorf("unsupported operation %q", a.operation)
	}

	resp, data, err := a.doSigned(ctx, method, targetURL, contentType, payload, accessKey, secretKey, sessionToken)
	if err != nil {
		return nil, err
	}

	// If autoCreateBucket is enabled and putObject failed with NoSuchBucket,
	// create the bucket and retry once.
	if a.operation == "putObject" && a.autoCreateBucket && resp.StatusCode == http.StatusNotFound && strings.Contains(string(data), "NoSuchBucket") {
		createResp, createData, createErr := a.doSigned(ctx, http.MethodPut, baseURL+"/", "", nil, accessKey, secretKey, sessionToken)
		if createErr != nil {
			return nil, fmt.Errorf("auto-create bucket %q: %w", bucket, createErr)
		}
		if createResp.StatusCode >= 400 && createResp.StatusCode != http.StatusConflict {
			return nil, fmt.Errorf("auto-create bucket %q: %s: %s", bucket, createResp.Status, strings.TrimSpace(string(createData)))
		}
		resp, data, err = a.doSigned(ctx, method, targetURL, contentType, payload, accessKey, secretKey, sessionToken)
		if err != nil {
			return nil, err
		}
	}

	m["http.status"] = resp.StatusCode
	if etag := resp.Header.Get("ETag"); etag != "" {
		m["CamelAwsS3ETag"] = etag
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("aws-s3 %s %s: %s: %s", a.operation, targetURL, resp.Status, strings.TrimSpace(string(data)))
	}

	switch a.operation {
	case "getObject", "listObjects":
		m[message.Body] = string(data)
		if ct := resp.Header.Get("Content-Type"); ct != "" {
			m[message.ContentType] = ct
		}
	}
	return m, nil
}

func (a awsS3Action) doSigned(ctx context.Context, method, targetURL, contentType string, payload []byte, accessKey, secretKey, sessionToken string) (*http.Response, []byte, error) {
	var body io.Reader
	if len(payload) > 0 {
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, targetURL, body)
	if err != nil {
		return nil, nil, err
	}
	if len(payload) > 0 {
		req.ContentLength = int64(len(payload))
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	nowFn := a.now
	if nowFn == nil {
		nowFn = time.Now
	}
	signAWSv4(req, payload, a.region, "s3", accessKey, secretKey, sessionToken, nowFn())

	resp, err := a.client.Do(req)
	if timedOut(ctx, err) {
		return nil, nil, fmt.Errorf("%s %s: %w", method, targetURL, clientTimeout(ctx, err, a.client, "socketTimeout", false))
	}
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBodySize))
	if timedOut(ctx, err) {
		return nil, nil, fmt.Errorf("%s %s: %w", method, targetURL, clientTimeout(ctx, err, a.client, "socketTimeout", true))
	}
	if err != nil {
		return nil, nil, fmt.Errorf("reading S3 response: %w", err)
	}
	return resp, data, nil
}

// signAWSv4 signs an HTTP request using AWS Signature Version 4 (AWS4-HMAC-SHA256).
func signAWSv4(req *http.Request, payload []byte, region, service, accessKey, secretKey, sessionToken string, now time.Time) {
	utc := now.UTC()
	amzDate := utc.Format("20060102T150405Z")
	dateStamp := utc.Format("20060102")
	payloadHash := sha256Hex(payload)

	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if sessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", sessionToken)
	}

	host := req.Host
	if host == "" {
		host = req.URL.Host
	}

	// Canonical URI: path segments RFC-3986 encoded, preserving '/'.
	canonicalURI := "/"
	if req.URL.Path != "" {
		canonicalURI = awsURIEncode(req.URL.Path, false)
	}

	// Canonical query string: sorted by encoded key, then encoded value.
	canonicalQuery := awsCanonicalQuery(req.URL.Query())

	// Canonical headers & signed headers.
	headersToSign := map[string]string{
		"host":                 strings.TrimSpace(host),
		"x-amz-content-sha256": payloadHash,
		"x-amz-date":           amzDate,
	}
	if sessionToken != "" {
		headersToSign["x-amz-security-token"] = strings.TrimSpace(sessionToken)
	}
	if ct := strings.TrimSpace(req.Header.Get("Content-Type")); ct != "" {
		headersToSign["content-type"] = ct
	}
	names := make([]string, 0, len(headersToSign))
	for k := range headersToSign {
		names = append(names, k)
	}
	sort.Strings(names)

	var canonHeaders strings.Builder
	for _, k := range names {
		canonHeaders.WriteString(k)
		canonHeaders.WriteByte(':')
		canonHeaders.WriteString(headersToSign[k])
		canonHeaders.WriteByte('\n')
	}
	signedHeaders := strings.Join(names, ";")

	canonicalRequest := strings.Join([]string{
		req.Method,
		canonicalURI,
		canonicalQuery,
		canonHeaders.String(),
		signedHeaders,
		payloadHash,
	}, "\n")

	credentialScope := fmt.Sprintf("%s/%s/%s/aws4_request", dateStamp, region, service)
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		credentialScope,
		sha256Hex([]byte(canonicalRequest)),
	}, "\n")

	kDate := hmacSHA256([]byte("AWS4"+secretKey), dateStamp)
	kRegion := hmacSHA256(kDate, region)
	kService := hmacSHA256(kRegion, service)
	kSigning := hmacSHA256(kService, "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))

	authHeader := fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		accessKey, credentialScope, signedHeaders, signature,
	)
	req.Header.Set("Authorization", authHeader)
}

func awsCanonicalQuery(values url.Values) string {
	if len(values) == 0 {
		return ""
	}
	type kv struct{ k, v string }
	var pairs []kv
	for k, vals := range values {
		ek := awsURIEncode(k, true)
		if len(vals) == 0 {
			pairs = append(pairs, kv{ek, ""})
			continue
		}
		for _, v := range vals {
			pairs = append(pairs, kv{ek, awsURIEncode(v, true)})
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].k != pairs[j].k {
			return pairs[i].k < pairs[j].k
		}
		return pairs[i].v < pairs[j].v
	})
	parts := make([]string, len(pairs))
	for i, p := range pairs {
		parts[i] = p.k + "=" + p.v
	}
	return strings.Join(parts, "&")
}

// awsURIEncode percent-encodes s per AWS SigV4 rules (RFC 3986 unreserved
// characters remain unencoded; '/' is preserved when encodeSlash is false).
func awsURIEncode(s string, encodeSlash bool) string {
	const upperHex = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' || (!encodeSlash && c == '/') {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(upperHex[c>>4])
			b.WriteByte(upperHex[c&0x0f])
		}
	}
	return b.String()
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(data))
	return mac.Sum(nil)
}
