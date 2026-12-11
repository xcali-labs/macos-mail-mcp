package health

// Guards for everything the health job reads, writes, runs and sends
// (security review, 2026-11-15).

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// openRegular opens a file for reading without following a final symlink and
// without blocking on a FIFO, and refuses anything but a regular file.
func openRegular(path string) (*os.File, os.FileInfo, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(fd), path)
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return nil, nil, fmt.Errorf("%s: not a regular file", path)
	}
	return f, info, nil
}

// readTail returns at most max bytes from the end of a regular file.
func readTail(path string, max int64) ([]byte, error) {
	f, info, err := openRegular(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return tailOf(f, info.Size(), max)
}

// tailOf reads the last max bytes of r, whose size was size when opened. The
// limit holds even if the file grows while it is read.
func tailOf(r io.ReadSeeker, size, max int64) ([]byte, error) {
	if size > max {
		if _, err := r.Seek(-max, io.SeekEnd); err != nil {
			return nil, err
		}
	}
	return io.ReadAll(io.LimitReader(r, max))
}

// readSmall reads a whole regular file that must not exceed max bytes.
func readSmall(path string, max int64) ([]byte, error) {
	f, _, err := openRegular(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := allOf(f, max)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return data, nil
}

// errTooLarge: a file over its read limit is refused, never read further.
var errTooLarge = errors.New("larger than the read limit")

// allOf reads r to the end, refusing more than max bytes.
func allOf(r io.Reader, max int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, errTooLarge
	}
	return data, nil
}

// writeAtomic writes data to a fresh temporary file (never through a symlink)
// and renames it over path.
func writeAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	_ = os.Remove(tmp) // a stale file or link from a killed run; Remove never follows it
	fd, err := syscall.Open(tmp, syscall.O_WRONLY|syscall.O_CREAT|syscall.O_EXCL|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return &os.PathError{Op: "create", Path: tmp, Err: err}
	}
	f := os.NewFile(uintptr(fd), tmp)
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

// ErrBusy means another health run holds the lock.
var ErrBusy = errors.New("another health check is running")

// Lock takes the health lock next to the state file, so the background job
// and a manual run never restart or post twice. It does not wait.
func Lock(statePath string) (unlock func(), err error) {
	if err := os.MkdirAll(filepath.Dir(statePath), 0o700); err != nil {
		return nil, err
	}
	p := filepath.Join(filepath.Dir(statePath), "health.lock")
	fd, err := syscall.Open(p, syscall.O_RDWR|syscall.O_CREAT|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: p, Err: err}
	}
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		syscall.Close(fd)
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrBusy
		}
		return nil, err
	}
	return func() { syscall.Flock(fd, syscall.LOCK_UN); syscall.Close(fd) }, nil
}

// noRedirect returns a copy of c that never follows a redirect: a 3xx comes
// back as the response itself.
func noRedirect(c *http.Client) *http.Client {
	cc := *c
	cc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &cc
}

var (
	hostnameRe  = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$`)
	installIDRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	versionRe   = regexp.MustCompile(`^[0-9A-Za-z.+-]{1,32}$`)
	appNameRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._-]{0,63}$`)
)

// supportURLAllowed accepts only a plain HTTPS URL to a public DNS name: no
// plain HTTP, no IP literal, no user info, query or fragment, no shorthand
// hosts, no non-ASCII. Where the name resolves is checked again at dial time.
func supportURLAllowed(raw string) bool {
	if raw == "" || len(raw) > 512 || !strings.HasPrefix(raw, "https://") {
		return false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] <= 0x20 || raw[i] >= 0x7f {
			return false
		}
	}
	if strings.ContainsAny(raw, "@?#\\") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Opaque != "" || u.Host == "" {
		return false
	}
	h := u.Hostname()
	if net.ParseIP(h) != nil || !hostnameRe.MatchString(h) {
		return false
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || p[0] == '0' || n < 1 || n > 65535 {
			return false
		}
	}
	return true
}

// blockedIP is an address a status event must never reach: this Mac, its
// local network, the tailnet, or anything not routable on the internet.
func blockedIP(ip net.IP) bool {
	if ip4 := ip.To4(); ip4 != nil {
		ip = ip4
	}
	if ip.IsLoopback() || ip.IsUnspecified() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() || ip.IsMulticast() {
		return true
	}
	for _, n := range blockedNets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

var blockedNets = func() []*net.IPNet {
	var out []*net.IPNet
	for _, c := range []string{
		"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15",
		"198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
		// IPv6 ranges that carry or translate an IPv4 address (IPv4-compatible,
		// IPv4-translated, NAT64, Teredo, 6to4) are refused whole, whatever
		// IPv4 address they carry; plus documentation and site-local space.
		"::/96", "::ffff:0:0:0/96", "64:ff9b::/96", "64:ff9b:1::/48", "2001::/32", "2001:db8::/32", "2002::/16",
		"fc00::/7", "fec0::/10",
	} {
		_, n, _ := net.ParseCIDR(c)
		out = append(out, n)
	}
	return out
}()

// guardDial refuses a connection to a blocked address after the name is
// resolved, so a public name that points at this Mac or the tailnet is
// refused too.
func guardDial(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if ip == nil || blockedIP(ip) {
		return fmt.Errorf("support alert refused: %s is not a public address", host)
	}
	return nil
}

// newSupportClient is the only client that sends status events: TLS
// verified, no proxy from the environment, no redirects, guarded dialing.
// roots and dial are for tests; production passes nil for both.
func newSupportClient(roots *x509.CertPool, dial func(ctx context.Context, network, addr string) (net.Conn, error)) *http.Client {
	if dial == nil {
		d := &net.Dialer{Timeout: 10 * time.Second, Control: guardDial}
		dial = d.DialContext
	}
	tr := &http.Transport{
		Proxy:               nil,
		DialContext:         dial,
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots},
		TLSHandshakeTimeout: 10 * time.Second,
		MaxIdleConns:        1,
		IdleConnTimeout:     30 * time.Second,
	}
	return noRedirect(&http.Client{Timeout: 15 * time.Second, Transport: tr})
}

// validInstallID: support sees a random id, never a name someone typed.
func validInstallID(s string) bool { return installIDRe.MatchString(s) }

// cleanVersion keeps a version string only when it looks like one.
func cleanVersion(s string) string {
	if versionRe.MatchString(s) {
		return s
	}
	return ""
}

// knownCause: only the causes this package defines leave the Mac.
func knownCause(c Cause) bool {
	switch c {
	case CauseOK, CauseNoInternet, CauseProxyDown, CauseBackend, CauseKeyRejected, CauseNoCredit,
		CauseRateLimited, CauseModelMissing, CauseOutage, CauseTLS:
		return true
	}
	return false
}

func knownEvent(e string) bool { return e == "down" || e == "recovered" || e == "repaired" }

// validEvent checks an event before it is sent or after it is loaded.
func validEvent(e SupportEvent) bool {
	if !validInstallID(e.Install) || !knownEvent(e.Event) || !knownCause(e.Cause) {
		return false
	}
	if _, err := time.Parse(time.RFC3339, e.At); err != nil {
		return false
	}
	if e.Since != "" {
		if _, err := time.Parse(time.RFC3339, e.Since); err != nil {
			return false
		}
	}
	return cleanVersion(e.Versions.ProxyApp) == e.Versions.ProxyApp && cleanVersion(e.Versions.Jan) == e.Versions.Jan
}

// validAppName: an app name that is safe in a path and never a pattern.
func validAppName(s string) bool { return appNameRe.MatchString(s) && !strings.Contains(s, "..") }
