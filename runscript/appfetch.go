package runscript

import "errors"

// fetchAppURL downloads an app published at a URL into a temp dir.
// TODO(runscript): port the HTTP directory-listing fetch.
func (c *Client) fetchAppURL(string) (dir string, cleanup func(), err error) {
	return "", func() {}, errors.New("app URLs are not supported yet")
}
