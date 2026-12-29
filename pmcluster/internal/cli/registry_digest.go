package cli

import (
	"context"

	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/credentials"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/registrypin"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/store"
)

// registryDigestResolver builds the registry v2 digest resolver backed by the
// stored registry credentials. A decrypt/lookup failure degrades to anonymous
// resolution: the registry's own 401/403 then names the failure on the deploy
// error path instead of hiding it.
func registryDigestResolver(st *store.Store, cipher *credentials.Cipher) registrypin.DigestResolver {
	creds := func(ctx context.Context, host string) (string, string, bool) {
		if st == nil || cipher == nil {
			return "", "", false
		}
		r, err := st.Registry(ctx, host)
		if err != nil {
			return "", "", false
		}
		pw, err := cipher.Decrypt(r.PasswordCiphertext)
		if err != nil {
			return "", "", false
		}
		return r.Username, string(pw), true
	}
	return registrypin.NewHTTPResolver(creds)
}
