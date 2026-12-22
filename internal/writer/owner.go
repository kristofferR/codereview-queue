package writer

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

const ownerFile = "owner.json"

// claimDirectory binds a native journal to this machine and path. A copy must
// never act on GitHub beside the original. A used journal without its claim
// is a copy too. takeOver says a person knows the original is gone.
func claimDirectory(dir string, used, takeOver bool) error {
	path := filepath.Join(dir, ownerFile)
	const advice = "If the original is gone, start it once with --take-over"
	var owner struct {
		Nonce string `json:"nonce"`
		ID    string `json:"id"`
	}
	data, err := os.ReadFile(path)
	switch {
	case takeOver || errors.Is(err, os.ErrNotExist) && !used:
	case errors.Is(err, os.ErrNotExist):
		return errors.New("this journal was used before, but not from here. " + advice)
	case err != nil:
		return err
	default:
		if err := v3.Decode(data, &owner); err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
		if id, _, err := ownershipID(dir, owner.Nonce); err != nil || id != owner.ID {
			return errors.New("this journal belongs to another machine or directory. " + advice)
		}
		return nil
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	owner.Nonce = fmt.Sprintf("%x", nonce)
	if owner.ID, _, err = ownershipID(dir, owner.Nonce); err != nil {
		return err
	}
	if data, err = json.Marshal(owner); err != nil {
		return err
	}
	if takeOver {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return saveOnce(dir, ownerFile, data)
}

// The system identifier is only a salted hash input. Never journal or log it.
// A copied journal on another machine can have an identical path and hostname.
func machineID() ([]byte, error) {
	var id string
	switch runtime.GOOS {
	case "linux":
		data, err := os.ReadFile("/etc/machine-id")
		if err != nil {
			return nil, err
		}
		id = strings.TrimSpace(string(data))
	case "darwin":
		data, err := exec.Command("/usr/sbin/ioreg", "-rd1", "-c", "IOPlatformExpertDevice").Output()
		if err != nil {
			return nil, err
		}
		for line := range strings.Lines(string(data)) {
			if _, value, found := strings.Cut(line, `"IOPlatformUUID" = "`); found {
				id, _, _ = strings.Cut(value, `"`)
				break
			}
		}
	}
	b, err := hex.DecodeString(strings.ReplaceAll(id, "-", ""))
	if err != nil || len(b) != 16 || !slices.ContainsFunc(b, func(v byte) bool { return v != 0 }) {
		return nil, errors.New("active writer needs a stable system identifier")
	}
	return b, nil
}

func ownershipID(dir, nonce string) (string, string, error) {
	host, err := localHost()
	if err != nil {
		return "", "", err
	}
	path, err := filepath.Abs(dir)
	if err != nil {
		return "", "", err
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return "", "", err
	}
	if len(nonce) != 32 {
		return "", "", errors.New("missing handover nonce")
	}
	id, err := machineID()
	if err != nil {
		return "", "", err
	}
	sum := sha256.Sum256(append([]byte(host+"\x00"+path+"\x00"+nonce), id...))
	return fmt.Sprintf("v3-%x", sum[:16]), host, nil
}

func saveOnce(dir, name string, data []byte) error {
	f, err := os.CreateTemp(dir, ".handover-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if err = os.Link(f.Name(), filepath.Join(dir, name)); err != nil {
		return err
	}
	return syncDirectory(dir)
}

func syncDirectory(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
