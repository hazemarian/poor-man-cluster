package runners

import (
	"errors"
	"fmt"
	"strings"
)

// ValidateImage checks github_runner_image before it is stored. The runner
// container is started with `docker run` under the node's daemon, so a value
// must be a plain Docker reference: no whitespace, no scheme, no option-like
// leading hyphen, and pinned to a tag or digest — `:latest` is refused because
// it would let an upstream push change what runs on the host.
func ValidateImage(image string) error {
	ref := strings.TrimSpace(image)
	if ref == "" {
		return errors.New("image is empty")
	}
	if len(ref) > 512 {
		return fmt.Errorf("image reference is %d bytes, over the 512-byte limit", len(ref))
	}
	if strings.HasPrefix(ref, "-") {
		return errors.New("image reference starts with '-'")
	}
	if strings.Contains(ref, "://") {
		return errors.New("image reference must not carry a scheme")
	}
	for _, r := range ref {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '.', r == '_', r == '/', r == ':', r == '@', r == '-':
		default:
			return fmt.Errorf("image reference contains %q", r)
		}
	}
	last := ref[strings.LastIndex(ref, "/")+1:]
	if i := strings.IndexByte(last, '@'); i >= 0 {
		if i == len(last)-1 {
			return errors.New("image reference has an empty digest")
		}
		return nil
	}
	i := strings.LastIndexByte(last, ':')
	if i < 0 || i == len(last)-1 {
		return errors.New("image reference must pin a tag or digest (e.g. repo/image:1.2.3)")
	}
	if strings.EqualFold(last[i+1:], "latest") {
		return errors.New("image reference must pin a tag or digest; :latest is not allowed")
	}
	return nil
}
