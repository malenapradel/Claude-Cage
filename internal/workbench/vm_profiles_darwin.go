package workbench

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	"github.com/Lee-xeo/Claude-Cage/internal/cage"
	"github.com/Lee-xeo/Claude-Cage/internal/containerenv"
	"golang.org/x/sys/unix"
	"golang.org/x/text/unicode/norm"
)

// Only the native Mac application has a picker for approving other profiles.
// Keep that authority out of the web, SSH, agent and mobile APIs.
type vmProfile struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Directory string `json:"directory"`
}

func (p vmProfile) config() string { return filepath.Join(p.Directory, "config.json") }

type vmRegistry struct {
	home, root, current string
}

var (
	errVMProfile = errors.New("profile")
	errVMName    = errors.New("name")
	errVMBusy    = errors.New("busy")
	errVMState   = errors.New("state")
	errVMJob     = errors.New("job")
)

func newVMRegistry(current string) (vmRegistry, error) {
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) || home == "/" {
		return vmRegistry{}, errVMProfile
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil {
		return vmRegistry{}, errVMProfile
	}
	return vmRegistry{home, filepath.Join(home, ".claude-cage"), current}, nil
}

func vmPrivate(path string, dir bool) (os.FileInfo, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	stat := fi.Sys().(*syscall.Stat_t)
	if fi.Mode().Perm()&0077 != 0 || int(stat.Uid) != os.Geteuid() ||
		dir && !fi.IsDir() || !dir && (!fi.Mode().IsRegular() || stat.Nlink != 1) {
		return nil, errVMProfile
	}
	return fi, nil
}

// IDs pin a physical directory, including its creation time. Neither path
// aliases nor a different directory moved into its place acquire the grant.
func (r vmRegistry) identity(dir string) (string, error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || !strings.HasPrefix(dir, r.home+"/") ||
		strings.ContainsAny(dir, "*?[]\\") || strings.IndexFunc(dir, unicode.IsControl) != -1 {
		return "", errVMProfile
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil || real != dir {
		return "", errVMProfile
	}
	fi, err := vmPrivate(dir, true)
	if err != nil {
		return "", errVMProfile
	}
	stat := fi.Sys().(*syscall.Stat_t)
	var fs syscall.Statfs_t
	if syscall.Statfs(dir, &fs) != nil || fs.Flags&unix.MNT_LOCAL == 0 {
		return "", errVMProfile
	}
	hash := sha256.Sum256([]byte(fmt.Sprintf("%d:%d:%v", stat.Dev, stat.Ino, stat.Birthtimespec)))
	return fmt.Sprintf("%x", hash[:16]), nil
}

func vmNameValid(name string) bool {
	return name != "" && utf8.RuneCountInString(name) <= 32 && name == strings.TrimSpace(name) &&
		strings.IndexFunc(name, func(c rune) bool { return unicode.IsControl(c) || unicode.In(c, unicode.Cf, unicode.Zl, unicode.Zp) }) == -1
}

func (r vmRegistry) index() string { return filepath.Join(r.root, "local-vms.json") }

// The default profile is implicit. New and explicitly approved profiles
// share one atomic, user-private index, never a scan of arbitrary folders.
func (r vmRegistry) records() ([]vmProfile, error) {
	// Preserve the original sharing rules on machines without a registry,
	// including machines with an older, non-private default directory.
	if _, err := os.Lstat(r.index()); os.IsNotExist(err) {
		return nil, nil
	}
	if _, err := vmPrivate(r.root, true); err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, errVMProfile
	}
	fi, err := vmPrivate(r.index(), false)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil || fi.Size() > 256<<10 {
		return nil, errVMProfile
	}
	var records []vmProfile
	b, err := os.ReadFile(r.index())
	if err != nil || json.Unmarshal(b, &records) != nil || records == nil || len(records) > 64 {
		return nil, errVMProfile
	}
	rootID, err := r.identity(r.root)
	if err != nil {
		return nil, err
	}
	for i, p := range records {
		if p.ID == rootID || len(p.ID) != 32 || !vmNameValid(p.Name) || !strings.HasPrefix(p.Directory, r.home+"/") ||
			filepath.Clean(p.Directory) != p.Directory || cage.StoragePathsOverlap(p.Directory, r.root) ||
			vmDuplicate(records[:i], p) {
			return nil, errVMProfile
		}
	}
	return records, nil
}

func vmDuplicate(records []vmProfile, p vmProfile) bool {
	return slices.ContainsFunc(records, func(other vmProfile) bool {
		return strings.EqualFold(norm.NFKC.String(other.Name), norm.NFKC.String(p.Name)) ||
			other.ID == p.ID || cage.StoragePathsOverlap(other.Directory, p.Directory)
	})
}

func (r vmRegistry) profiles() ([]vmProfile, error) {
	records, err := r.records()
	if err != nil {
		return nil, err
	}
	id, err := r.identity(r.root)
	if err != nil {
		return nil, err
	}
	profiles := append([]vmProfile{{ID: id, Directory: r.root}}, records...)
	// An explicitly launched independent configuration is already selected by
	// this window. Don't persist it until the user approves the folder.
	if filepath.Base(r.current) == "config.json" {
		dir := filepath.Dir(r.current)
		if current, err := r.identity(dir); err == nil && !slices.ContainsFunc(profiles, func(p vmProfile) bool {
			return p.ID == current || cage.StoragePathsOverlap(p.Directory, dir)
		}) {
			profiles = append(profiles, vmProfile{ID: current, Directory: dir})
		}
	}
	return profiles, nil
}

// Check the grant again immediately before probing, starting or opening.
// Native storage moves use a marked state symlink; bare links are unsafe.
func (r vmRegistry) check(p vmProfile) error {
	id, err := r.identity(p.Directory)
	if err != nil || id != p.ID || containerenv.Configured(p.Directory) {
		return errVMProfile
	}
	// Workload and desktop control locks belong to the whole directory.
	// Never reinterpret a nonstandard active filename as config.json.
	if filepath.Base(r.current) != "config.json" && sameControllerConfig(filepath.Join(filepath.Dir(r.current), "config.json"), p.config()) {
		return errVMProfile
	}
	for _, file := range []string{"config.json", "account.json", "control.json", "control.lock", "control-start.lock", "environment-storage.json", "environment-storage.lock", "resource-limits.json", "initialization.json", "environment.json", "workbench.json", "projects.json"} {
		if _, err := vmPrivate(filepath.Join(p.Directory, file), false); err != nil && !os.IsNotExist(err) {
			return errVMProfile
		}
	}
	if _, err := vmPrivate(filepath.Join(p.Directory, "desktop-entry"), true); err != nil && !os.IsNotExist(err) {
		return errVMProfile
	}
	state := filepath.Join(p.Directory, "state")
	if fi, err := os.Lstat(state); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		if _, err := vmPrivate(filepath.Join(p.Directory, "environment-storage.json"), false); err != nil {
			return errVMProfile
		}
		loc, err := cage.GetStorageLocation(p.Directory)
		if err != nil || !loc.Custom {
			return errVMProfile
		}
	} else if err == nil && !fi.IsDir() || err != nil && !os.IsNotExist(err) {
		return errVMProfile
	}
	if fi, err := os.Lstat(filepath.Join(state, "lima")); err == nil && !fi.IsDir() || err != nil && !os.IsNotExist(err) {
		return errVMProfile
	}
	if cage.ValidateProfileLimaSocketPaths(p.Directory) != nil {
		return errVMProfile
	}
	return nil
}

func vmLock(path string) (*os.File, error) {
	if _, err := vmPrivate(path, false); err != nil && !os.IsNotExist(err) {
		return nil, errVMProfile
	}
	f, err := openControlLockFile(path, os.O_CREATE|os.O_RDWR)
	if err != nil {
		return nil, errVMProfile
	}
	if lockController(f) != nil {
		f.Close()
		return nil, errVMBusy
	}
	return f, nil
}

func (r vmRegistry) add(name, dir string) (vmProfile, error) {
	name = strings.TrimSpace(name)
	if !vmNameValid(name) {
		return vmProfile{}, errVMName
	}
	lock, err := vmLock(filepath.Join(r.root, "local-vms.lock"))
	if err != nil {
		return vmProfile{}, err
	}
	defer lock.Close()
	records, err := r.records()
	if err != nil || len(records) >= 64 {
		return vmProfile{}, errVMProfile
	}
	creating := dir == ""
	if creating {
		// A sibling (not a nested profile) also has its own sibling download
		// directory. No default workbench or account files are copied.
		dir = filepath.Join(r.home, ".claude-cage-"+randomToken()[:8])
		if os.Mkdir(dir, 0700) != nil {
			return vmProfile{}, errVMProfile
		}
		defer func() {
			if creating {
				_ = os.Remove(dir)
			}
		}() // only our empty directory
	}
	id, err := r.identity(dir)
	p := vmProfile{ID: id, Name: name, Directory: dir}
	if err != nil || cage.StoragePathsOverlap(dir, r.root) || r.check(p) != nil {
		return vmProfile{}, errVMProfile
	}
	if vmDuplicate(records, p) {
		return vmProfile{}, errVMName
	}
	// Never approve a guest-writable project or another workload's storage.
	for _, other := range append(records, vmProfile{Directory: r.root}) {
		for _, pair := range [][2]string{{other.Directory, dir}, {dir, other.Directory}} {
			if err := vmSeparate(pair[0], pair[1]); err != nil {
				return vmProfile{}, err
			}
		}
	}
	if !creating {
		if _, err := cage.Load(p.config()); err != nil {
			return vmProfile{}, errVMProfile
		}
	}
	if err := writePrivate(r.index(), append(records, p)); err != nil {
		return vmProfile{}, errVMProfile
	}
	creating = false
	return p, nil
}

func vmSeparate(owner, candidate string) error {
	server := Server{profile: owner}
	projects, err := server.readSharedProjects()
	if err != nil {
		return errVMProfile
	}
	var prefs struct{ Workspace string }
	if b, err := os.ReadFile(filepath.Join(owner, "workbench.json")); err == nil {
		if json.Unmarshal(b, &prefs) != nil {
			return errVMProfile
		}
		if prefs.Workspace != "" {
			projects.Paths = append(projects.Paths, prefs.Workspace)
		}
	} else if !os.IsNotExist(err) {
		return errVMProfile
	}
	storage, err := cage.StoragePrivatePaths(owner)
	if err != nil {
		return errVMProfile
	}
	reserved, err := cage.StoragePrivatePaths(candidate)
	if err != nil {
		return errVMProfile
	}
	reserved = append(reserved, candidate)
	for _, root := range append(append(storage, projects.Paths...), cage.DefaultEnvironmentDir(owner)) {
		real, err := cage.StoragePhysicalPath(root)
		if err != nil {
			return errVMProfile
		}
		for _, dir := range reserved {
			target, err := cage.StoragePhysicalPath(dir)
			if err != nil || cage.StoragePathsOverlap(real, target) {
				return errVMProfile
			}
		}
	}
	return nil
}

func managedVMDirectories() ([]string, error) {
	r, err := newVMRegistry("")
	if err != nil {
		return nil, err
	}
	records, err := r.records()
	if err != nil {
		return nil, err
	}
	var dirs []string
	for _, p := range records {
		dirs = append(dirs, p.Directory)
		if id, err := r.identity(p.Directory); err == nil && id == p.ID {
			storage, err := cage.StoragePrivatePaths(p.Directory)
			if err != nil {
				return nil, err
			}
			dirs = append(dirs, storage...)
		}
	}
	return dirs, nil
}
