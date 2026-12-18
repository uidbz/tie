package runscript

import "os"

// fetchAppURL downloads the files an app URL lists (or the one file it names)
// into a fresh temp dir, returned with its cleanup.
func (c *Client) fetchAppURL(appURL string) (dir string, cleanup func(), err error) {
	files, err := ListFilesFromURL(appURL)
	if err != nil {
		return "", nil, err
	}
	tmp, err := os.MkdirTemp("", c.s.brand.tempPrefix())
	if err != nil {
		return "", nil, err
	}
	cleanup = func() { os.RemoveAll(tmp) }
	if err := downloadURLs(files, tmp); err != nil {
		cleanup()
		return "", nil, err
	}
	return tmp, cleanup, nil
}
