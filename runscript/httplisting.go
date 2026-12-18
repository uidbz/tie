package runscript

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/net/html"
)

// listingClient bounds every remote-listing request: http.Get used
// http.DefaultClient, so a stalled host hung the script forever.
var listingClient = &http.Client{Timeout: 30 * time.Second}

// downloadClient fetches app files: no whole-request cap (a large file
// failed at the 30 s listing timeout), but bounded connect and
// time-to-first-byte so a dead host still fails.
var downloadClient = &http.Client{Transport: &http.Transport{
	Proxy:                 http.ProxyFromEnvironment,
	DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
	TLSHandshakeTimeout:   15 * time.Second,
	ResponseHeaderTimeout: 60 * time.Second,
	IdleConnTimeout:       90 * time.Second,
}}

// ListFilesFromURL handles both directory listings and direct file URLs
func ListFilesFromURL(inputURL string) ([]string, error) {
	parsedURL, err := url.Parse(inputURL)
	if err != nil {
		return nil, fmt.Errorf("invalid URL: %w", err)
	}

	// Heuristic: if the path has a file extension, treat it as a file
	if ext := path.Ext(parsedURL.Path); ext != "" {
		return []string{parsedURL.String()}, nil
	}

	// Ensure trailing slash for directory URLs
	if !strings.HasSuffix(parsedURL.Path, "/") {
		parsedURL.Path += "/"
		inputURL = parsedURL.String()
	}

	resp, err := listingClient.Get(inputURL)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch URL: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("bad status: %s", resp.Status)
	}

	var files []string
	seen := map[string]string{} // base name -> URL
	z := html.NewTokenizer(resp.Body)

	for {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			// io.EOF is the end of the document; anything else is a
			// truncated listing, which used to be accepted silently
			//. An empty listing would upload an empty app.
			if err := z.Err(); err != io.EOF {
				return nil, fmt.Errorf("reading listing %s: %w", inputURL, err)
			}
			if len(files) == 0 {
				return nil, fmt.Errorf("no files listed at %s", inputURL)
			}
			return files, nil
		case html.StartTagToken:
			t := z.Token()
			if t.Data == "a" {
				for _, attr := range t.Attr {
					if attr.Key != "href" {
						continue
					}
					href := attr.Val
					if href == "../" || strings.HasPrefix(href, "?") || href == "" {
						continue
					}
					// Subdirectory links ("sub/") are index pages, not files:
					// downloading them saved an HTML listing under the
					// directory's name.
					if strings.HasSuffix(href, "/") {
						continue
					}
					// ResolveReference understands absolute http(s) hrefs and
					// query strings; hand-building url.URL{Path: href} treated
					// "http://other/x" as path text on this host.
					ref, err := url.Parse(href)
					if err != nil {
						continue
					}
					full := parsedURL.ResolveReference(ref)
					if full.Scheme != "http" && full.Scheme != "https" {
						continue // skip mailto:, javascript:, data:, ...
					}
					// A decoded base name with separators or traversal is
					// hostile or broken; downloadURLs would refuse it, so
					// drop it here too.
					base := path.Base(full.Path)
					if !safeLocalName(base) {
						continue
					}
					// Two links with one base name would overwrite each
					// other in the download dir.
					if prev, dup := seen[base]; dup {
						if prev == full.String() {
							continue
						}
						return nil, fmt.Errorf("listing %s has two files named %q (%s, %s)", inputURL, base, prev, full.String())
					}
					seen[base] = full.String()
					files = append(files, full.String())
				}
			}
		}
	}
}

// downloadURLs downloads the content of each URL and saves it using the original filename.
func downloadURLs(urls []string, outputDir string) error {
	for _, link := range urls {
		if err := downloadOne(link, outputDir); err != nil {
			return err
		}
	}
	return nil
}

// downloadOne fetches one URL into outputDir. It is a separate function so the
// response and file handles close per iteration: defer-in-loop kept every
// handle open until downloadURLs returned.
func downloadOne(link, outputDir string) error {
	parsedURL, err := url.Parse(link)
	if err != nil {
		return fmt.Errorf("invalid URL %s: %w", link, err)
	}

	// url.Path is already percent-decoded, so a listing link like
	// "..%5C..%5Cevil.bat" arrives here as a base name containing backslashes,
	// which filepath.Join on Windows reads as separators and escapes
	// outputDir. Reject anything that is not a plain local name.
	filename := path.Base(parsedURL.Path)
	if filename == "" || filename == "/" {
		return fmt.Errorf("could not determine filename from URL: %s", link)
	}
	if !safeLocalName(filename) {
		return fmt.Errorf("refusing unsafe filename %q from URL %s", filename, link)
	}

	resp, err := downloadClient.Get(link)
	if err != nil {
		return fmt.Errorf("failed to download %s: %w", link, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("bad status for %s: %s", link, resp.Status)
	}

	filePath := filepath.Join(outputDir, filename)
	// Backstop against platform path quirks: the joined path must still sit
	// directly inside outputDir (filepath.IsLocal only accepts relative paths,
	// so containment is checked with Rel).
	if rel, err := filepath.Rel(outputDir, filePath); err != nil || rel != filename {
		return fmt.Errorf("refusing to write outside %s: %s", outputDir, filePath)
	}
	out, err := os.Create(filePath)
	if err != nil {
		return fmt.Errorf("failed to create file %s: %w", filePath, err)
	}
	if _, err := io.Copy(out, resp.Body); err != nil {
		out.Close()
		return fmt.Errorf("failed to write to file %s: %w", filePath, err)
	}
	if err := out.Close(); err != nil {
		return fmt.Errorf("failed to write to file %s: %w", filePath, err)
	}
	return nil
}

// safeLocalName reports whether name is a single plain file name: no path
// separators in either style, no traversal, and safe for filepath.IsLocal.
func safeLocalName(name string) bool {
	if name == "." || name == ".." {
		return false
	}
	if strings.ContainsAny(name, `/\`) {
		return false
	}
	return filepath.IsLocal(name)
}
