package claude

import (
	"errors"
	"io/fs"
	"log"
	"os"
	"os/exec"
	osuser "os/user"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"

	"github.com/unsady/den/internal/config"
)

// User is who claude runs as. claude needs only its own folder, so not
// root, and not the agent, which could then read the token in its
// environment.
const User = "claude"

// account is the user claude runs as, or nil when it runs as den itself:
// den is not root, as in tests, or the system has no such user.
var account = sync.OnceValue(func() *syscall.Credential {
	if os.Geteuid() != 0 {
		return nil
	}
	u, err := osuser.Lookup(User)
	if err != nil {
		log.Printf("claude: runs as root: %v", err)
		return nil
	}
	uid, err1 := strconv.ParseUint(u.Uid, 10, 32)
	gid, err2 := strconv.ParseUint(u.Gid, 10, 32)
	if err := errors.Join(err1, err2); err != nil {
		log.Printf("claude: runs as root: %v", err)
		return nil
	}
	return &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}
})

// runAs makes cmd run as claude's user.
func runAs(cmd *exec.Cmd) {
	if a := account(); a != nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: a}
	}
}

// give hands paths that den made to claude's user.
func give(paths ...string) error {
	a := account()
	if a == nil {
		return nil
	}
	for _, p := range paths {
		if err := os.Lchown(p, int(a.Uid), int(a.Gid)); err != nil {
			return err
		}
	}
	return nil
}

// prepare lets claude's user run the binary and own its config folder.
// The binary and the folders above stay den's, so claude cannot change
// what den runs next.
func prepare(cfg config.Config) error {
	a := account()
	if a == nil {
		return os.MkdirAll(ConfigDir(cfg), 0o700)
	}
	for _, p := range []string{filepath.Join(cfg.State, "claude"), filepath.Dir(Path(cfg)), Path(cfg)} {
		if err := os.Chmod(p, 0o755); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}

	dir := ConfigDir(cfg)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Uid == a.Uid {
		return nil
	}
	// The folder is root's, from a den that ran claude as root: claude's
	// user has not run yet, so nothing in it can be a link it planted.
	return filepath.WalkDir(dir, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return give(p)
	})
}
