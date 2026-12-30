package gitexport

import (
	"context"
	"errors"
	"maps"
	"net"
	"net/url"
	"os"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	git "github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport"
	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	"github.com/go-git/go-git/v5/storage/memory"
	"golang.org/x/crypto/ssh"
	"golang.org/x/net/proxy"

	"github.com/damnedmaker/any-skills/internal/config"
)

// Manifest is the file at the root of the branch that lists the folders the
// export made, one <tenant>/<skill> per line. It changes nothing else.
const Manifest = ".any-skills-export"

// The library's SSH handshake knows no deadline and takes no dialer, but it
// dials through a proxy when told to: this one puts the deadline it is given as
// the host on the connection. It dials as the library itself would.
const dialScheme = "any-skills-deadline"

func init() {
	proxy.RegisterDialerType(dialScheme, func(u *url.URL, _ proxy.Dialer) (proxy.Dialer, error) {
		d, err := time.ParseDuration(u.Host)
		return deadlineDialer(d), err
	})
}

// deadlineDialer closes off every exchange on its connections after that long.
type deadlineDialer time.Duration

func (d deadlineDialer) Dial(network, addr string) (net.Conn, error) {
	return d.DialContext(context.Background(), network, addr)
}

func (d deadlineDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	c, err := proxy.Dial(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	return c, c.SetDeadline(time.Now().Add(time.Duration(d)))
}

// The errors of a sync are fixed text: the library's own may quote the URL,
// the key file or what the server said.
var (
	errKey     = errors.New("the SSH key file cannot be read or holds no private key without a passphrase")
	errHostKey = errors.New("the git server shows another host key than export.git.host_key")
	errTimeout = errors.New("the git server did not answer in time")
	errFetch   = errors.New("the branch cannot be read: check the address, the network and that the key may read the repository")
	errPush    = errors.New("the push was refused: check that the key may write and that the branch takes pushes")
	errContent = errors.New("the branch holds something the export cannot read")
)

// Remote is the branch the export writes to, over SSH.
type Remote struct {
	config.ExportGit
	Timeout time.Duration // of one sync, 2 minutes when 0

	abandoned chan result // of an exchange that outlived its sync
}

type result struct {
	done      map[string]plumbing.Hash
	conflicts []string
	err       error
}

// busy reports whether an exchange that outlived its sync still runs; there is
// no other sync until it has ended.
func (r *Remote) busy() bool {
	if r.abandoned == nil {
		return false
	}
	select {
	case <-r.abandoned:
		r.abandoned = nil
		return false
	default:
		return true
	}
}

// sync makes the branch hold the folders of want and returns what it holds
// afterwards, and the folders it left alone because the export did not make them.
// The caller has seen that the remote is not busy.
func (r *Remote) sync(ctx context.Context, st *memory.Storage, want map[string]plumbing.Hash) (map[string]plumbing.Hash, []string, error) {
	auth, err := r.auth()
	if err != nil {
		return nil, nil, err
	}
	timeout := r.Timeout
	if timeout == 0 {
		timeout = 2 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// The handshake does not watch ctx either, so a server that hangs is left
	// behind instead of holding up the shutdown; its deadline ends it later,
	// after that of ctx, so a hanging server is reported as one.
	ch := make(chan result, 1)
	go func(r Remote) {
		done, conflicts, err := r.exchange(ctx, st, auth, maps.Clone(want), transport.ProxyOptions{URL: dialScheme + "://" + (timeout + time.Second).String()})
		ch <- result{done, conflicts, err}
	}(*r)
	select {
	case <-ctx.Done():
		r.abandoned = ch
		return nil, nil, errTimeout
	case res := <-ch:
		switch {
		case res.err == nil:
		case auth.wrongHost.Load():
			res.err = errHostKey
		case !errors.Is(res.err, errFetch) && !errors.Is(res.err, errPush):
			res.err = errContent
		}
		return res.done, res.conflicts, res.err
	}
}

// exchange returns errFetch, errPush or what went wrong with the content.
func (r Remote) exchange(ctx context.Context, st *memory.Storage, auth *sshAuth, want map[string]plumbing.Hash, dial transport.ProxyOptions) (map[string]plumbing.Hash, []string, error) {
	rem := git.NewRemote(st, &gitconfig.RemoteConfig{Name: "origin", URLs: []string{r.URL}})
	branch, tracking := plumbing.NewBranchReferenceName(r.Branch), plumbing.NewRemoteReferenceName("origin", r.Branch)
	err := rem.FetchContext(ctx, &git.FetchOptions{Auth: auth, Depth: 1, Tags: git.NoTags, ProxyOptions: dial,
		RefSpecs: []gitconfig.RefSpec{gitconfig.RefSpec("+" + branch + ":" + tracking)}})
	root, parents := entries{}, []plumbing.Hash(nil)
	switch {
	case errors.Is(err, transport.ErrEmptyRemoteRepository), errors.Is(err, git.NoMatchingRefSpecError{}):
		// no branch yet: the first commit makes it
	case err != nil:
		return nil, nil, errFetch
	default:
		ref, err := st.Reference(tracking)
		if err != nil {
			return nil, nil, err
		}
		commit, err := object.GetCommit(st, ref.Hash())
		if err != nil {
			return nil, nil, err
		}
		parents = []plumbing.Hash{commit.Hash}
		if root, err = readTree(st, commit.TreeHash); err != nil {
			return nil, nil, err
		}
	}
	done, changed, conflicts, err := merge(st, root, want)
	if err != nil {
		return nil, nil, err
	}
	if len(changed) == 0 {
		return done, conflicts, nil
	}
	tree, err := root.write(st)
	if err != nil {
		return nil, nil, err
	}
	who := object.Signature{Name: "any-skills", Email: "any-skills@localhost", When: time.Now().UTC()}
	o := st.NewEncodedObject()
	c := object.Commit{Author: who, Committer: who, TreeHash: tree, ParentHashes: parents,
		Message: "Export published skills\n\n" + strings.Join(changed, "\n") + "\n"}
	if err := c.Encode(o); err != nil {
		return nil, nil, err
	}
	h, err := st.SetEncodedObject(o)
	if err == nil {
		err = st.SetReference(plumbing.NewHashReference(branch, h))
	}
	if err != nil {
		return nil, nil, err
	}
	// not a forced push: a commit made since the fetch refuses it, and the next pass starts from that one
	if err := rem.PushContext(ctx, &git.PushOptions{Auth: auth, ProxyOptions: dial, RefSpecs: []gitconfig.RefSpec{gitconfig.RefSpec(branch + ":" + branch)}}); err != nil {
		return nil, nil, errPush
	}
	return done, conflicts, nil
}

// merge puts the folders of want into root, takes out those that the manifest
// lists and want does not, and writes the new manifest.
func merge(st *memory.Storage, root entries, want map[string]plumbing.Hash) (done map[string]plumbing.Hash, changed, conflicts []string, err error) {
	owned := map[string]bool{}
	e, listed := root[Manifest]
	if listed {
		b, err := object.GetBlob(st, e.Hash)
		if err != nil {
			return nil, nil, nil, err
		}
		text, err := (&object.File{Blob: *b}).Contents()
		if err != nil {
			return nil, nil, nil, err
		}
		for line := range strings.Lines(text) {
			if dir := strings.TrimSpace(line); validDir(dir) {
				owned[dir] = true
			}
		}
	}
	all := maps.Clone(owned)
	for dir := range want {
		all[dir] = true
	}
	done = map[string]plumbing.Hash{}
	tenants := map[string]entries{}
	for _, dir := range slices.Sorted(maps.Keys(all)) {
		tenant, skill, _ := strings.Cut(dir, "/")
		if tenants[tenant] == nil {
			tenants[tenant] = entries{}
			if e, ok := root[tenant]; ok && e.Mode == filemode.Dir {
				if tenants[tenant], err = readTree(st, e.Hash); err != nil {
					return nil, nil, nil, err
				}
			} else if ok {
				tenants[tenant] = nil // a file or a link of that name is not ours
			}
		}
		t := tenants[tenant]
		have, exists := t[skill]
		h, wanted := want[dir]
		// A folder the list lacks is somebody's, identical or not. Without any
		// list, one that holds just what would be written is taken back.
		foreign := exists && !owned[dir] && (listed || have.Hash != h || have.Mode != filemode.Dir)
		switch {
		case t == nil || wanted && foreign:
			delete(owned, dir)
			if wanted {
				conflicts = append(conflicts, dir)
			}
			continue
		case wanted && h == unreadable:
			done[dir] = h
			continue
		case !wanted:
			delete(owned, dir)
			delete(t, skill)
			if !exists {
				continue
			}
		default:
			owned[dir], done[dir] = true, h
			if exists && have.Hash == h && have.Mode == filemode.Dir {
				continue
			}
			t.set(skill, filemode.Dir, h)
		}
		changed = append(changed, dir)
		if len(t) == 0 {
			delete(root, tenant)
			continue
		}
		th, err := t.write(st)
		if err != nil {
			return nil, nil, nil, err
		}
		root.set(tenant, filemode.Dir, th)
	}
	var text strings.Builder
	for _, dir := range slices.Sorted(maps.Keys(owned)) {
		text.WriteString(dir + "\n")
	}
	h, err := writeBlob(st, []byte(text.String()))
	if err != nil {
		return nil, nil, nil, err
	}
	if root[Manifest].Hash != h && (len(owned) > 0 || len(changed) > 0) {
		changed = append(changed, Manifest)
		root.set(Manifest, filemode.Regular, h)
	}
	return done, changed, conflicts, nil
}

// entries are the entries of one tree by name.
type entries map[string]object.TreeEntry

func (t entries) set(name string, mode filemode.FileMode, h plumbing.Hash) {
	t[name] = object.TreeEntry{Name: name, Mode: mode, Hash: h}
}

func (t entries) write(st *memory.Storage) (plumbing.Hash, error) {
	list := slices.Collect(maps.Values(t))
	sort.Sort(object.TreeEntrySorter(list))
	o := st.NewEncodedObject()
	if err := (&object.Tree{Entries: list}).Encode(o); err != nil {
		return plumbing.ZeroHash, err
	}
	return st.SetEncodedObject(o)
}

func readTree(st *memory.Storage, h plumbing.Hash) (entries, error) {
	t, err := object.GetTree(st, h)
	if err != nil {
		return nil, err
	}
	out := entries{}
	for _, e := range t.Entries {
		out[e.Name] = e
	}
	return out, nil
}

// sshAuth logs in with one key to a server with one known host key.
type sshAuth struct {
	config    ssh.ClientConfig
	wrongHost atomic.Bool
}

var _ gitssh.AuthMethod = (*sshAuth)(nil)

func (*sshAuth) Name() string   { return "ssh-key" }
func (*sshAuth) String() string { return "ssh-key" }

func (a *sshAuth) ClientConfig() (*ssh.ClientConfig, error) {
	c := a.config
	return &c, nil
}

// auth reads the key file at each sync, so a changed Secret needs no restart.
func (r Remote) auth() (*sshAuth, error) {
	pem, err := os.ReadFile(r.KeyFile)
	if err != nil {
		return nil, errKey
	}
	signer, err := ssh.ParsePrivateKey(pem)
	if err != nil {
		return nil, errKey
	}
	host, _, _, _, err := ssh.ParseAuthorizedKey([]byte(r.HostKey))
	if err != nil {
		return nil, errHostKey
	}
	ep, err := transport.NewEndpoint(r.URL)
	if err != nil {
		return nil, errFetch
	}
	algorithms := []string{host.Type()}
	if host.Type() == ssh.KeyAlgoRSA {
		algorithms = []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256}
	}
	a := &sshAuth{}
	fixed := ssh.FixedHostKey(host)
	a.config = ssh.ClientConfig{User: ep.User, Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}, HostKeyAlgorithms: algorithms, Timeout: 15 * time.Second,
		HostKeyCallback: func(name string, addr net.Addr, key ssh.PublicKey) error {
			err := fixed(name, addr, key)
			if err != nil {
				a.wrongHost.Store(true)
			}
			return err
		}}
	return a, nil
}
