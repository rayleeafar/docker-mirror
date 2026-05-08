package registry

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Client is an HTTP client for communicating with the upstream Docker registry.
type Client struct {
	httpClient  *http.Client
	baseURL     string
	credentials *Credentials
}

// Credentials holds optional credentials for authenticating to the upstream registry.
type Credentials struct {
	Username string
	Password string
}

// NewClient creates a new registry client pointing at the given base URL.
func NewClient(baseURL string, timeout time.Duration, maxIdleConns int) *Client {
	tr := &http.Transport{
		MaxIdleConns:       maxIdleConns,
		IdleConnTimeout:    90 * time.Second,
		DisableCompression: false,
	}

	return &Client{
		httpClient: &http.Client{
			Timeout:   timeout,
			Transport: tr,
		},
		baseURL: strings.TrimRight(baseURL, "/"),
	}
}

// SetCredentials sets the credentials for upstream authentication.
func (c *Client) SetCredentials(username, password string) {
	c.credentials = &Credentials{Username: username, Password: password}
}

// ClearCredentials removes upstream credentials.
func (c *Client) ClearCredentials() {
	c.credentials = nil
}

// Ping checks connectivity with the upstream registry.
func (c *Client) Ping() error {
	req, err := http.NewRequest("GET", c.baseURL+"/v2/", nil)
	if err != nil {
		return err
	}
	c.addAuth(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("upstream ping: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("upstream ping returned %d", resp.StatusCode)
	}
	return nil
}

// GetBlob fetches a blob from the upstream registry and returns the body as a byte slice.
func (c *Client) GetBlob(repository, digest string) (*UpstreamResponse, error) {
	url := fmt.Sprintf("%s/v2/%s/blobs/%s", c.baseURL, repository, digest)
	return c.doRequest("GET", url, nil)
}

// HeadBlob checks if a blob exists in the upstream registry.
func (c *Client) HeadBlob(repository, digest string) (*UpstreamResponse, error) {
	url := fmt.Sprintf("%s/v2/%s/blobs/%s", c.baseURL, repository, digest)
	return c.doRequest("HEAD", url, nil)
}

// GetBlobReader fetches a blob from the upstream and returns a streaming response.
// The caller must close resp.Body.
func (c *Client) GetBlobReader(repository, digest string) (*http.Response, error) {
	url := fmt.Sprintf("%s/v2/%s/blobs/%s", c.baseURL, repository, digest)
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}
	c.addAuth(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("upstream get blob: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("upstream get blob %s returned %d", digest, resp.StatusCode)
	}

	return resp, nil
}

// GetManifest fetches a manifest from the upstream registry.
func (c *Client) GetManifest(repository, reference string) (*UpstreamResponse, error) {
	url := fmt.Sprintf("%s/v2/%s/manifests/%s", c.baseURL, repository, reference)

	headers := http.Header{}
	for _, mt := range ManifestMediaTypes {
		headers.Add("Accept", mt)
	}

	return c.doRequestWithHeaders("GET", url, headers, nil)
}

// HeadManifest checks if a manifest exists in the upstream registry.
func (c *Client) HeadManifest(repository, reference string) (*UpstreamResponse, error) {
	url := fmt.Sprintf("%s/v2/%s/manifests/%s", c.baseURL, repository, reference)

	headers := http.Header{}
	for _, mt := range ManifestMediaTypes {
		headers.Add("Accept", mt)
	}

	return c.doRequestWithHeaders("HEAD", url, headers, nil)
}

// ListRepositories lists repositories from the upstream catalog.
func (c *Client) ListRepositories(n int, last string) (*RepositoryList, error) {
	url := fmt.Sprintf("%s/v2/_catalog?n=%d", c.baseURL, n)
	if last != "" {
		url += "&last=" + last
	}

	resp, err := c.doRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}

	var list RepositoryList
	if err := json.Unmarshal(resp.Body, &list); err != nil {
		return nil, fmt.Errorf("parse catalog: %w", err)
	}

	return &list, nil
}

// doRequest performs an HTTP request to the upstream registry and reads the full body.
func (c *Client) doRequest(method, url string, body io.Reader) (*UpstreamResponse, error) {
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		return nil, err
	}
	c.addAuth(req)
	req.Header.Set("Accept-Encoding", "identity")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("upstream request: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read upstream response: %w", err)
	}

	return &UpstreamResponse{
		StatusCode:     resp.StatusCode,
		Body:           respBody,
		ContentType:    resp.Header.Get(HeaderContentType),
		ContentDigest:  resp.Header.Get(HeaderContentDigest),
		ContentLength:  int64(len(respBody)),
	}, nil
}

// doRequestWithHeaders performs an HTTP request with custom headers.
func (c *Client) doRequestWithHeaders(method, url string, headers http.Header, body io.Reader) (*UpstreamResponse, error) {
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		return nil, err
	}
	c.addAuth(req)

	for k, vals := range headers {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}

	req.Header.Set("Accept-Encoding", "identity")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("upstream request: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read upstream response: %w", err)
	}

	return &UpstreamResponse{
		StatusCode:     resp.StatusCode,
		Body:           respBody,
		ContentType:    resp.Header.Get(HeaderContentType),
		ContentDigest:  resp.Header.Get(HeaderContentDigest),
		ContentLength:  int64(len(respBody)),
	}, nil
}

// addAuth adds authentication headers if credentials are configured.
func (c *Client) addAuth(req *http.Request) {
	if c.credentials != nil {
		req.SetBasicAuth(c.credentials.Username, c.credentials.Password)
	}
}
