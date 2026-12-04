package apply

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"aead.dev/minisign"
	"github.com/78tacos/dnscrypt-updater/internal/githubrel"
)

func verifyArchive(archivePath string, sig []byte, pubKey, assetName string) error {
	if pubKey == "" {
		pubKey = githubrel.MinisignPubKey
	}
	var pk minisign.PublicKey
	if err := pk.UnmarshalText([]byte(pubKey)); err != nil {
		return fmt.Errorf("minisign public key: %w", err)
	}
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()

	r := minisign.NewReader(f)
	if _, err := io.Copy(io.Discard, r); err != nil {
		return fmt.Errorf("read archive for minisign: %w", err)
	}
	if r.Verify(pk, sig) {
		return checkTrustedComment(sig, assetName)
	}

	raw, err := os.ReadFile(archivePath)
	if err != nil {
		return err
	}
	if minisign.Verify(pk, raw, sig) {
		return checkTrustedComment(sig, assetName)
	}
	return fmt.Errorf("minisign verification failed for %s (pubkey %s)", archivePath, pubKey)
}

// checkTrustedComment binds a verified signature to the expected release asset
// so an older officially signed archive cannot be substituted. The trusted
// comment is covered by the global signature checked during verification.
func checkTrustedComment(sig []byte, assetName string) error {
	if assetName == "" {
		return nil
	}
	var s minisign.Signature
	if err := s.UnmarshalText(sig); err != nil {
		return fmt.Errorf("parse minisign signature: %w", err)
	}
	want := filepath.Base(assetName)
	for _, f := range strings.FieldsFunc(s.TrustedComment, func(r rune) bool { return r == '\t' || r == ' ' }) {
		if name, ok := strings.CutPrefix(f, "file:"); ok && name == want {
			return nil
		}
	}
	return fmt.Errorf("minisign trusted comment does not name %s", want)
}
