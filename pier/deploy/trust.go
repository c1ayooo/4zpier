package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/c1ayooo/4zops/ops"
)

// Trust says how the host's key was checked on a connection.
type Trust string

const (
	// TrustNew is a host seen for the first time: its key was probed and
	// recorded before any credential was offered, and the caller is told so.
	TrustNew Trust = "new"
	// TrustKnown is a host whose key matched the recorded fingerprint.
	TrustKnown Trust = "known"
)

// HostKeys is the record of which SSH key was trusted for each endpoint. An
// endpoint without a record is trusted on first contact and recorded; one
// whose key no longer matches is refused until Retrust says otherwise.
type HostKeys struct {
	path    string
	mu      sync.Mutex
	entries map[string]string
}

// OpenHostKeys loads the record at path. An empty path keeps the record in
// memory for the life of the process. A missing file is an empty record; an
// unreadable one is reported, never replaced by an empty one.
func OpenHostKeys(path string) (*HostKeys, error) {
	k := &HostKeys{path: strings.TrimSpace(path), entries: map[string]string{}}
	if k.path == "" {
		return k, nil
	}
	data, err := os.ReadFile(k.path)
	if errors.Is(err, os.ErrNotExist) {
		return k, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取主机指纹记录 %s：%w", k.path, err)
	}
	if err := json.Unmarshal(data, &k.entries); err != nil {
		return nil, fmt.Errorf("主机指纹记录 %s 无法解析：%w", k.path, err)
	}
	if k.entries == nil {
		k.entries = map[string]string{}
	}
	return k, nil
}

func (k *HostKeys) lookup(addr string) string {
	if k == nil {
		return ""
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.entries[addr]
}

func (k *HostKeys) record(addr, fingerprint string) error {
	if k == nil {
		return nil
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	next := make(map[string]string, len(k.entries)+1)
	for a, f := range k.entries {
		next[a] = f
	}
	next[addr] = fingerprint
	if err := k.save(next); err != nil {
		return err
	}
	k.entries = next
	return nil
}

func (k *HostKeys) forget(addr string) error {
	if k == nil {
		return nil
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if _, there := k.entries[addr]; !there {
		return nil
	}
	next := make(map[string]string, len(k.entries))
	for a, f := range k.entries {
		if a != addr {
			next[a] = f
		}
	}
	if err := k.save(next); err != nil {
		return err
	}
	k.entries = next
	return nil
}

// save writes the whole record and renames it into place, so a failed write
// leaves the previous record rather than half of the new one.
func (k *HostKeys) save(entries map[string]string) error {
	if k.path == "" {
		return nil
	}
	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(k.path), 0o700); err != nil {
		return fmt.Errorf("保存主机指纹记录 %s：%w", k.path, err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(k.path), ".known-hosts-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(name, 0o600); err != nil {
		return err
	}
	return os.Rename(name, k.path)
}

// addr is the SSH endpoint of the host, host:port with the default port
// filled in.
func (h Host) addr() string {
	addr := strings.TrimSpace(h.Addr)
	if _, _, err := net.SplitHostPort(addr); err == nil {
		return addr
	}
	return net.JoinHostPort(addr, "22")
}

// connection builds the validated connection record for the endpoint. The
// validation is ops': host shape, port range, user name and authentication
// method are checked in one place.
func (h Host) connection(fingerprint string) (ops.Connection, error) {
	host, portStr, err := net.SplitHostPort(h.addr())
	if err != nil {
		return ops.Connection{}, fmt.Errorf("主机地址 %q 无效（需要 host 或 host:port）：%w", h.Addr, err)
	}
	var port int
	if _, err := fmt.Sscanf(portStr, "%d", &port); err != nil {
		return ops.Connection{}, fmt.Errorf("主机端口 %q 无效", portStr)
	}
	auth := ops.AuthPassword
	if strings.TrimSpace(h.Key) != "" {
		auth = ops.AuthKey
	}
	actor := strings.TrimSpace(h.Actor)
	if actor == "" {
		actor = "4zpier"
	}
	conn, err := ops.NewConnection(ops.ConnectionSpec{
		Kind: ops.KindSSH, Host: host, Port: port, Username: strings.TrimSpace(h.User),
		Auth: auth, Fingerprint: fingerprint,
		Source: ops.Source{Kind: ops.SourceManual, Operator: actor},
	})
	if err != nil {
		return ops.Connection{}, fmt.Errorf("主机 %s 的连接信息无效：%w", h.Addr, err)
	}
	return conn, nil
}

// dial connects to the host and returns the client with the fingerprint that
// was trusted to do it. Without a record the host is probed first — no
// credential is offered until its key is written down — and the probe result
// is what gets recorded. With a record the dial itself refuses a changed key.
func (d *Deployer) dial(ctx context.Context, h Host) (*clientConn, error) {
	if strings.TrimSpace(h.Password) == "" && strings.TrimSpace(h.Key) == "" {
		return nil, errors.New("主机没有给出认证方式：口令或私钥")
	}
	dialer := d.dialer()
	if h.Retrust {
		if err := d.Keys.forget(h.addr()); err != nil {
			return nil, err
		}
	}
	recorded := d.Keys.lookup(h.addr())
	trust := TrustKnown
	if recorded == "" {
		conn, err := h.connection("")
		if err != nil {
			return nil, err
		}
		fp, err := ops.Probe(ctx, dialer, conn)
		if err != nil {
			return nil, fmt.Errorf("探测 %s 的主机指纹：%w", h.Addr, err)
		}
		if err := d.Keys.record(h.addr(), fp); err != nil {
			return nil, err
		}
		recorded, trust = fp, TrustNew
	}
	conn, err := h.connection(recorded)
	if err != nil {
		return nil, err
	}
	cred := ops.Credential{Password: h.Password}
	if strings.TrimSpace(h.Key) != "" {
		cred = ops.Credential{PrivateKey: h.Key, Passphrase: h.Passphrase}
	}
	c, err := ops.Dial(ctx, dialer, conn, cred)
	if err != nil {
		return nil, fmt.Errorf("连接 %s@%s：%w", strings.TrimSpace(h.User), h.Addr, err)
	}
	return &clientConn{Client: c, fingerprint: recorded, trust: trust}, nil
}
