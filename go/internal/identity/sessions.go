package identity

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
)

// Session store bounds.
const (
	MaxSessions     = 8192
	MaxUserSessions = 16
	maxSessionFile  = 4 << 20
)

// errFull means the store holds MaxSessions live sessions.
var errFull = errors.New("session store is full")

// session is one stored session. Only the SHA-256 of its token is kept.
type session struct {
	Digest  string `json:"digest"`
	UserID  string `json:"user_id"`
	Login   string `json:"login"`
	Scope   string `json:"scope"`
	Created int64  `json:"created"`
	Expires int64  `json:"expires"`
}

type sessionFile struct {
	Version  int       `json:"version"`
	Sessions []session `json:"sessions"`
}

// sessions is an in-memory map persisted as one private JSON file. Every
// change rewrites the file atomically before it takes effect, so a crash
// keeps either the old or the new set. No database or daemon is involved.
type sessions struct {
	mu   sync.Mutex
	path string
	byID map[string]session
}

// openSessions loads the store at path, a private regular file of this
// user, and drops the sessions of users that keep(user) refuses and the
// sessions that expired before now.
func openSessions(path string, keep func(user string) bool, now int64) (*sessions, error) {
	s := &sessions{path: path, byID: map[string]session{}}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("the GitHub session store must be a private regular file: %w", err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 || !ok || int(sys.Uid) != os.Geteuid() || st.Size() > maxSessionFile {
		return nil, fmt.Errorf("the GitHub session store must be a private regular file")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxSessionFile+1))
	if err != nil {
		return nil, err
	}
	var file sessionFile
	if err := json.Unmarshal(data, &file); err != nil || file.Version != 1 {
		return nil, fmt.Errorf("the GitHub session store is unreadable")
	}
	changed := false
	for _, e := range file.Sessions {
		if e.Expires <= now || !keep(e.UserID) {
			changed = true
			continue
		}
		s.byID[e.Digest] = e
	}
	if changed {
		if err := s.persist(s.byID); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func tokenDigest(token string) string {
	sum := digest(token)
	return hex.EncodeToString(sum[:])
}

// persist writes next as the store's content. Call with mu held.
func (s *sessions) persist(next map[string]session) error {
	file := sessionFile{Version: 1, Sessions: make([]session, 0, len(next))}
	for _, e := range next {
		file.Sessions = append(file.Sessions, e)
	}
	slices.SortFunc(file.Sessions, func(a, b session) int {
		if a.Digest < b.Digest {
			return -1
		}
		if a.Digest > b.Digest {
			return 1
		}
		return 0
	})
	data, err := json.Marshal(file)
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	f, err := os.CreateTemp(dir, ".sessions-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(f.Name(), s.path); err != nil {
		return err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
	s.byID = next
	return nil
}

// create stores a new session. It drops expired sessions and keeps at most
// MaxUserSessions of one user, the newest.
func (s *sessions) create(token string, e session, now int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := map[string]session{}
	var own []session
	for k, v := range s.byID {
		if v.Expires <= now {
			continue
		}
		next[k] = v
		if v.UserID == e.UserID {
			own = append(own, v)
		}
	}
	slices.SortFunc(own, func(a, b session) int { return int(b.Created - a.Created) })
	for _, old := range own[min(len(own), MaxUserSessions-1):] {
		delete(next, old.Digest)
	}
	if len(next) >= MaxSessions {
		return errFull
	}
	e.Digest = tokenDigest(token)
	next[e.Digest] = e
	return s.persist(next)
}

// lookup returns the live session of a token.
func (s *sessions) lookup(token string, now int64) (session, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.byID[tokenDigest(token)]
	if !ok || e.Expires <= now {
		return session{}, false
	}
	return e, true
}

// remove deletes the session of a token, if any.
func (s *sessions) remove(token string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := tokenDigest(token)
	if _, ok := s.byID[key]; !ok {
		return nil
	}
	next := make(map[string]session, len(s.byID))
	for k, v := range s.byID {
		if k != key {
			next[k] = v
		}
	}
	return s.persist(next)
}
