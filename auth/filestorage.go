package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// FileStorage implements Storage as a directory of small JSON files, one per record. Several
// processes may use one directory at the same time, so it suits replicas that share a
// read-write-many volume (NFS, CephFS, EFS) where a database would be more than the job needs.
//
// It takes no locks and keeps nothing in memory. What makes that safe:
//   - A record is written to a temporary file and renamed into place. Rename is atomic, so a
//     reader sees the whole old record or the whole new one, never part of one.
//   - A file is named by the SHA-256 of its key, so no key (a bearer token from a request,
//     say) can name a path outside the directory, and tokens do not show in a listing.
//   - TakePendingConsent claims a record by renaming it away. Only one rename of a given file
//     succeeds, on whichever replica, so a consent is claimed once.
//
// What it does not give is a transaction across records. Two writers of one key leave the
// last one's record. Sweep on one replica can remove an unused client in the moment another
// replica starts an authorization for it, which then fails and is started again. On NFS,
// mount with lookupcache=positive (or none): the default also caches "no such file", and a
// replica that looked for a record before another replica stored it can go on missing it for
// up to a minute (a remembered consent, say, so its screen is shown again). Every replica must
// run as the same UID: files are 0600 in 0700 directories.
//
// Layout: <dir>/<kind>/<sha256 of key>.json, the kinds being the Bucket* names. Files with
// any other suffix are temporary and are removed by Sweep once they are an hour old.
type FileStorage struct {
	dir string
}

var (
	_ Sweeper      = (*FileStorage)(nil)
	_ UserIterator = (*FileStorage)(nil)
	_ TokenTaker   = (*FileStorage)(nil)
)

const (
	fileRecordExt = ".json"
	// fileStaleTemp is how old a temporary file must be before Sweep removes it. A live one
	// exists for the milliseconds a write takes.
	fileStaleTemp = time.Hour
)

var fileKinds = []string{
	BucketAuthCodes, BucketAccessTokens, BucketRefreshTokens,
	BucketClients, BucketUsers, BucketUsersByGitHub, BucketUsersByIdentity,
	BucketSessions, BucketSessionsByToken, BucketAuthRequests,
	BucketPendingConsents, BucketConsents,
}

// fileConsent is a remembered consent. The file name is a hash, so the record itself says
// which client it keeps in use.
type fileConsent struct {
	UserID    string    `json:"user_id"`
	ClientID  string    `json:"client_id"`
	GrantedAt time.Time `json:"granted_at"`
}

// NewFileStorage opens, creating it if need be, the store in dir. It fails when dir cannot be
// written, so a read-only or missing volume stops startup instead of the first sign-in.
func NewFileStorage(dir string) (*FileStorage, error) {
	if dir == "" {
		return nil, errors.New("file auth store: no directory given")
	}
	for _, kind := range fileKinds {
		if err := os.MkdirAll(filepath.Join(dir, kind), 0700); err != nil {
			return nil, fmt.Errorf("file auth store: %w", err)
		}
	}
	probe, err := os.CreateTemp(filepath.Join(dir, BucketAuthRequests), ".probe-*")
	if err != nil {
		return nil, fmt.Errorf("file auth store: %s is not writable: %w", dir, err)
	}
	probe.Close()
	os.Remove(probe.Name())
	return &FileStorage{dir: dir}, nil
}

// Close implements Storage. There is nothing to release.
func (s *FileStorage) Close() error { return nil }

func (s *FileStorage) path(kind, key string) string {
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(s.dir, kind, hex.EncodeToString(sum[:])+fileRecordExt)
}

// put writes v as the record for key, replacing any other, atomically.
func (s *FileStorage) put(kind, key string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	dst := s.path(kind, key)
	// The temporary file is in the record's own directory: a rename is atomic only within
	// one filesystem. CreateTemp makes it 0600.
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".tmp-*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), dst)
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}

// readFile reads a whole file. On NFS a file another replica replaced or removed between this
// client's lookup and its read answers ESTALE; looking it up again settles which.
func readFile(path string) ([]byte, error) {
	for attempt := 0; ; attempt++ {
		data, err := os.ReadFile(path)
		if err == nil || attempt == 2 || !errors.Is(err, syscall.ESTALE) {
			return data, err
		}
	}
}

// get reads the record for key into v. It returns notFound when there is none, and any other
// error as it is: the store could not answer, which is not the same as "gone".
func (s *FileStorage) get(kind, key string, v any, notFound error) error {
	data, err := readFile(s.path(kind, key))
	if errors.Is(err, fs.ErrNotExist) {
		return notFound
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("file auth store: %s record: %w", kind, err)
	}
	return nil
}

// del removes the record for key and reports whether this call removed it.
func (s *FileStorage) del(kind, key string) (bool, error) {
	return removeFile(s.path(kind, key))
}

func removeFile(path string) (bool, error) {
	err := os.Remove(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// each calls fn with the path and contents of every record of a kind. A record removed while
// the scan runs is skipped. Temporary files, when reap is set, are removed once stale.
func (s *FileStorage) each(ctx context.Context, kind string, reap bool, fn func(path string, data []byte) error) error {
	dir := filepath.Join(s.dir, kind)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		path := filepath.Join(dir, e.Name())
		if !strings.HasSuffix(e.Name(), fileRecordExt) {
			if info, err := e.Info(); reap && err == nil && info.Mode().IsRegular() && isStaleTemp(e.Name(), info.ModTime(), time.Now()) {
				os.Remove(path)
			}
			continue
		}
		data, err := readFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if err := fn(path, data); err != nil {
			return err
		}
	}
	return nil
}

// Authorization codes

func (s *FileStorage) StoreAuthCode(ctx context.Context, code *AuthorizationCode) error {
	return s.put(BucketAuthCodes, code.Code, code)
}

func (s *FileStorage) GetAuthCode(ctx context.Context, code string) (*AuthorizationCode, error) {
	rec := &AuthorizationCode{}
	if err := s.get(BucketAuthCodes, code, rec, ErrTokenNotFound); err != nil {
		return nil, err
	}
	return rec, nil
}

func (s *FileStorage) DeleteAuthCode(ctx context.Context, code string) error {
	_, err := s.del(BucketAuthCodes, code)
	return err
}

// Access tokens

func (s *FileStorage) StoreAccessToken(ctx context.Context, token *AccessToken) error {
	return s.put(BucketAccessTokens, token.Token, token)
}

func (s *FileStorage) GetAccessToken(ctx context.Context, token string) (*AccessToken, error) {
	rec := &AccessToken{}
	if err := s.get(BucketAccessTokens, token, rec, ErrTokenNotFound); err != nil {
		return nil, err
	}
	return rec, nil
}

func (s *FileStorage) DeleteAccessToken(ctx context.Context, token string) error {
	_, err := s.del(BucketAccessTokens, token)
	return err
}

// Refresh tokens

func (s *FileStorage) StoreRefreshToken(ctx context.Context, token *RefreshToken) error {
	return s.put(BucketRefreshTokens, token.Token, token)
}

func (s *FileStorage) GetRefreshToken(ctx context.Context, token string) (*RefreshToken, error) {
	rec := &RefreshToken{}
	if err := s.get(BucketRefreshTokens, token, rec, ErrTokenNotFound); err != nil {
		return nil, err
	}
	return rec, nil
}

func (s *FileStorage) DeleteRefreshToken(ctx context.Context, token string) error {
	_, err := s.del(BucketRefreshTokens, token)
	return err
}

// Clients

func (s *FileStorage) StoreClient(ctx context.Context, client *RegisteredClient) error {
	return s.put(BucketClients, client.ClientID, client)
}

func (s *FileStorage) GetClient(ctx context.Context, clientID string) (*RegisteredClient, error) {
	rec := &RegisteredClient{}
	if err := s.get(BucketClients, clientID, rec, ErrClientNotFound); err != nil {
		return nil, err
	}
	return rec, nil
}

func (s *FileStorage) DeleteClient(ctx context.Context, clientID string) error {
	_, err := s.del(BucketClients, clientID)
	return err
}

func (s *FileStorage) ListClients(ctx context.Context) ([]*RegisteredClient, error) {
	var clients []*RegisteredClient
	err := s.each(ctx, BucketClients, false, func(_ string, data []byte) error {
		c := &RegisteredClient{}
		if err := json.Unmarshal(data, c); err != nil {
			return fmt.Errorf("file auth store: client record: %w", err)
		}
		clients = append(clients, c)
		return nil
	})
	return clients, err
}

// Users

// StoreUser writes the user before its indexes, so an index never names a user that is not
// there yet.
func (s *FileStorage) StoreUser(ctx context.Context, user *User) error {
	if err := s.put(BucketUsers, user.ID, user); err != nil {
		return err
	}
	if user.Provider != "" && user.Issuer != "" && user.Subject != "" {
		key := string(identityKey(user.Provider, user.Issuer, user.Subject))
		if err := s.put(BucketUsersByIdentity, key, user.ID); err != nil {
			return err
		}
	}
	if user.GitHubLogin == "" {
		return nil
	}
	return s.put(BucketUsersByGitHub, user.GitHubLogin, user.ID)
}

func (s *FileStorage) GetUser(ctx context.Context, userID string) (*User, error) {
	rec := &User{}
	if err := s.get(BucketUsers, userID, rec, ErrUserNotFound); err != nil {
		return nil, err
	}
	return rec, nil
}

func (s *FileStorage) userByIndex(ctx context.Context, kind, key string) (*User, error) {
	var id string
	if err := s.get(kind, key, &id, ErrUserNotFound); err != nil {
		return nil, err
	}
	return s.GetUser(ctx, id)
}

func (s *FileStorage) GetUserByGitHubLogin(ctx context.Context, login string) (*User, error) {
	return s.userByIndex(ctx, BucketUsersByGitHub, login)
}

func (s *FileStorage) GetUserByIdentity(ctx context.Context, provider, issuer, subject string) (*User, error) {
	return s.userByIndex(ctx, BucketUsersByIdentity, string(identityKey(provider, issuer, subject)))
}

// ForEachUser implements UserIterator. It is for startup checks, not for the request path.
func (s *FileStorage) ForEachUser(ctx context.Context, fn func(*User) error) error {
	return s.each(ctx, BucketUsers, false, func(path string, data []byte) error {
		var u User
		if err := json.Unmarshal(data, &u); err != nil {
			return fmt.Errorf("file auth store: user record %s: %w", path, err)
		}
		return fn(&u)
	})
}

// Sessions

func (s *FileStorage) StoreSession(ctx context.Context, session *AuthSession) error {
	if err := s.put(BucketSessions, session.SessionID, session); err != nil {
		return err
	}
	return s.put(BucketSessionsByToken, session.AccessToken, session.SessionID)
}

func (s *FileStorage) GetSession(ctx context.Context, sessionID string) (*AuthSession, error) {
	rec := &AuthSession{}
	if err := s.get(BucketSessions, sessionID, rec, ErrSessionNotFound); err != nil {
		return nil, err
	}
	return rec, nil
}

func (s *FileStorage) GetSessionByAccessToken(ctx context.Context, token string) (*AuthSession, error) {
	var id string
	if err := s.get(BucketSessionsByToken, token, &id, ErrSessionNotFound); err != nil {
		return nil, err
	}
	return s.GetSession(ctx, id)
}

// UpdateSessionLastUsed reads the session and writes it back. Two replicas doing so at once
// leave one of their two times, which is all a last-used time needs.
func (s *FileStorage) UpdateSessionLastUsed(ctx context.Context, sessionID string, lastUsed time.Time) error {
	session, err := s.GetSession(ctx, sessionID)
	if err != nil {
		return err
	}
	session.LastUsedAt = lastUsed
	return s.put(BucketSessions, sessionID, session)
}

func (s *FileStorage) DeleteSession(ctx context.Context, sessionID string) error {
	session, err := s.GetSession(ctx, sessionID)
	if err == nil {
		if _, err := s.del(BucketSessionsByToken, session.AccessToken); err != nil {
			return err
		}
	}
	// An unreadable session is removed all the same; only its index entry is left behind.
	_, err = s.del(BucketSessions, sessionID)
	return err
}

// Pending auth requests

func (s *FileStorage) StoreAuthRequest(ctx context.Context, req *PendingAuthRequest) error {
	return s.put(BucketAuthRequests, req.ID, req)
}

func (s *FileStorage) GetAuthRequest(ctx context.Context, id string) (*PendingAuthRequest, error) {
	rec := &PendingAuthRequest{}
	if err := s.get(BucketAuthRequests, id, rec, errors.New("auth request not found")); err != nil {
		return nil, err
	}
	return rec, nil
}

func (s *FileStorage) DeleteAuthRequest(ctx context.Context, id string) error {
	_, err := s.del(BucketAuthRequests, id)
	return err
}

// Consent

func (s *FileStorage) StorePendingConsent(ctx context.Context, pc *PendingConsent) error {
	return s.put(BucketPendingConsents, pc.ID, pc)
}

// TakePendingConsent claims a pending consent: it is returned and removed only when it
// exists, has not expired, and bindingHash matches the one stored with it. A mismatch leaves
// the record in place, and an expired record is removed (see BoltStorage.TakePendingConsent).
//
// The claim is a rename of the record to a name of this call's own. Of several calls racing
// for one record, on any replicas, one rename succeeds and the rest find nothing.
func (s *FileStorage) TakePendingConsent(ctx context.Context, id, bindingHash string) (*PendingConsent, error) {
	if id == "" {
		return nil, ErrConsentNotFound
	}
	var rec PendingConsent
	if err := s.get(BucketPendingConsents, id, &rec, ErrConsentNotFound); err != nil {
		return nil, err
	}
	if time.Now().After(rec.ExpiresAt) {
		if _, err := s.del(BucketPendingConsents, id); err != nil {
			return nil, err
		}
		return nil, ErrConsentExpired
	}
	if subtle.ConstantTimeCompare([]byte(rec.BindingHash), []byte(bindingHash)) != 1 {
		return nil, ErrConsentBindingMismatch
	}

	path := s.path(BucketPendingConsents, id)
	claim, err := os.CreateTemp(filepath.Dir(path), fmt.Sprintf(".claim-%d-*", time.Now().Unix()))
	if err != nil {
		return nil, err
	}
	claim.Close()
	defer os.Remove(claim.Name())
	if err := os.Rename(path, claim.Name()); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrConsentNotFound
		}
		return nil, err
	}

	// What was claimed is what counts: the record may have been stored again since it was read.
	data, err := readFile(claim.Name())
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			_ = os.Link(claim.Name(), path)
		}
		return nil, err
	}
	var claimed PendingConsent
	if err := json.Unmarshal(data, &claimed); err != nil {
		return nil, fmt.Errorf("file auth store: %s record: %w", BucketPendingConsents, err)
	}
	if time.Now().After(claimed.ExpiresAt) {
		return nil, ErrConsentExpired
	}
	if subtle.ConstantTimeCompare([]byte(claimed.BindingHash), []byte(bindingHash)) != 1 {
		// Another browser's record took the id in between. Put it back unless a newer one is
		// already there (Link does not replace).
		_ = os.Link(claim.Name(), path)
		return nil, ErrConsentBindingMismatch
	}
	return &claimed, nil
}

func (s *FileStorage) StoreConsent(ctx context.Context, userID, clientID string) error {
	return s.put(BucketConsents, string(consentKey(userID, clientID)),
		fileConsent{UserID: userID, ClientID: clientID, GrantedAt: time.Now()})
}

func (s *FileStorage) HasConsent(ctx context.Context, userID, clientID string) (bool, error) {
	var rec fileConsent
	err := s.get(BucketConsents, string(consentKey(userID, clientID)), &rec, ErrConsentNotFound)
	if errors.Is(err, ErrConsentNotFound) {
		return false, nil
	}
	return err == nil, err
}

// Sweep implements Sweeper, with the rules of BoltStorage.Sweep. It also removes temporary
// files a crashed write left behind, which it does not count.
//
// Every replica sweeps, and they may overlap: a removal is counted only by the replica whose
// remove succeeded. There is no transaction, so a client can lose its record in the moment
// another replica starts using it; that authorization fails and the client registers again.
func (s *FileStorage) Sweep(ctx context.Context, now time.Time, unusedClientAge time.Duration) (int, error) {
	removed := 0
	remove := func(path string) error {
		ok, err := removeFile(path)
		if ok {
			removed++
		}
		return err
	}

	inUse := map[string]bool{}
	for _, kind := range []string{BucketAuthRequests, BucketPendingConsents, BucketAuthCodes, BucketAccessTokens, BucketRefreshTokens} {
		err := s.each(ctx, kind, true, func(path string, data []byte) error {
			var rec struct {
				ExpiresAt time.Time `json:"expires_at"`
				ClientID  string    `json:"client_id"`
				Request   struct {
					ClientID string `json:"client_id"`
				} `json:"request"`
			}
			if json.Unmarshal(data, &rec) != nil {
				return nil // not ours to judge
			}
			if !rec.ExpiresAt.IsZero() && now.After(rec.ExpiresAt) {
				return remove(path)
			}
			inUse[rec.ClientID] = true
			inUse[rec.Request.ClientID] = true
			return nil
		})
		if err != nil {
			return removed, err
		}
	}
	err := s.each(ctx, BucketConsents, true, func(_ string, data []byte) error {
		var rec fileConsent
		if json.Unmarshal(data, &rec) == nil {
			inUse[rec.ClientID] = true
		}
		return nil
	})
	if err != nil {
		return removed, err
	}
	err = s.each(ctx, BucketClients, true, func(path string, data []byte) error {
		var c RegisteredClient
		if json.Unmarshal(data, &c) != nil || c.IsStatic || inUse[c.ClientID] {
			return nil
		}
		if now.Sub(c.CreatedAt) > unusedClientAge {
			return remove(path)
		}
		return nil
	})
	if err != nil {
		return removed, err
	}
	// The remaining kinds hold nothing that expires; only their stale temporary files go.
	for _, kind := range []string{BucketUsers, BucketUsersByGitHub, BucketUsersByIdentity, BucketSessions, BucketSessionsByToken} {
		if err := s.each(ctx, kind, true, func(string, []byte) error { return nil }); err != nil {
			return removed, err
		}
	}
	return removed, nil
}

// isStaleTemp reports whether a non-.json temporary file is old enough for Sweep to remove.
// For .claim-<unix>-<rand> files created by take/TakePendingConsent, the age is measured from
// the claim timestamp in the name rather than ModTime, because POSIX rename(2) preserves the
// original record's mtime (which for a refresh token is typically older than fileStaleTemp).
func isStaleTemp(name string, modTime, now time.Time) bool {
	if rest, ok := strings.CutPrefix(name, ".claim-"); ok {
		if tsStr, _, hasDash := strings.Cut(rest, "-"); hasDash {
			if ts, err := strconv.ParseInt(tsStr, 10, 64); err == nil {
				return now.Sub(time.Unix(ts, 0)) > fileStaleTemp
			}
		}
	}
	return now.Sub(modTime) > fileStaleTemp
}

// take claims the record for key and decodes it into v: the file is renamed away first, so of
// several replicas taking one record exactly one succeeds and the rest get notFound.
func (s *FileStorage) take(kind, key string, v any, notFound error) error {
	path := s.path(kind, key)
	// Renamed straight to a fresh random name carrying the claim timestamp: a miss (any bogus
	// token) touches nothing, and Sweep will not mistake an old token's mtime for a stale claim.
	claim := filepath.Join(filepath.Dir(path), fmt.Sprintf(".claim-%d-%s", time.Now().Unix(), generateSecureToken(12)))
	if err := os.Rename(path, claim); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return notFound
		}
		return err
	}
	defer os.Remove(claim)
	data, err := readFile(claim)
	if err != nil {
		// A transient read failure must not destroy the claimed record; Link puts it back
		// without clobbering a newer record if one took its place.
		if !errors.Is(err, fs.ErrNotExist) {
			_ = os.Link(claim, path)
		}
		return err
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("file auth store: %s record: %w", kind, err)
	}
	return nil
}

// TakeAuthCode implements TokenTaker.
func (s *FileStorage) TakeAuthCode(ctx context.Context, code string) (*AuthorizationCode, error) {
	var rec AuthorizationCode
	if err := s.take(BucketAuthCodes, code, &rec, ErrTokenNotFound); err != nil {
		return nil, err
	}
	return &rec, nil
}

// TakeRefreshToken implements TokenTaker.
func (s *FileStorage) TakeRefreshToken(ctx context.Context, token string) (*RefreshToken, error) {
	var rec RefreshToken
	if err := s.take(BucketRefreshTokens, token, &rec, ErrTokenNotFound); err != nil {
		return nil, err
	}
	return &rec, nil
}
