// techo5-plex makes a TECHO5 device a Plex player: casting apps find it on the home network (GDM) or
// through the linked Plex account, and what they cast is played by the device's own DLNA renderer. On
// a TECHO5 with the add-on API, it also takes voice commands from Home Assistant (internal/voice) and
// plays what they ask for on the device itself.
//
// It is an add-on, run from userdata at boot (see README.md). It is based on kevin909867's plexcast,
// TECHO5 PR #691.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/HuskerMinion/techo5-plex/internal/companion"
	"github.com/HuskerMinion/techo5-plex/internal/dlna"
	"github.com/HuskerMinion/techo5-plex/internal/gdm"
	"github.com/HuskerMinion/techo5-plex/internal/linkpage"
	"github.com/HuskerMinion/techo5-plex/internal/netguard"
	"github.com/HuskerMinion/techo5-plex/internal/plextv"
	"github.com/HuskerMinion/techo5-plex/internal/pubsub"
	"github.com/HuskerMinion/techo5-plex/internal/redact"
	"github.com/HuskerMinion/techo5-plex/internal/state"
	"github.com/HuskerMinion/techo5-plex/internal/voice"
	"github.com/HuskerMinion/techo5/echod/pkg/addonapi"
)

// version is stamped by build.sh.
var version = "0.3.0-dev"

func main() {
	var (
		dataDir   = flag.String("data", "/data/techo5-linux/plex", "where the state file (client identifier, account) is kept")
		iface     = flag.String("iface", "wlan0", "the network interface to answer GDM searches and announce on")
		renderer  = flag.String("renderer", dlna.DefaultDescription, "the DLNA renderer's description URL (TECHO5's own, on 127.0.0.1)")
		name      = flag.String("name", "", "the name Plex lists the player as (default: the renderer's name)")
		port      = flag.Int("port", companion.Port, "the Companion control port")
		pagePort  = flag.Int("page-port", linkpage.Port, "the link page's port (0 for none)")
		videoSize = flag.String("video-size", "1280x720", "the largest picture asked of the server (1920x1080 suits the Skylight)")
		device    = flag.String("device", "Echo Show", "the device model the account records")
		debug     = flag.Bool("debug", false, "log at debug level")
		showVer   = flag.Bool("version", false, "print the version and exit")
	)
	flag.Parse()
	if *showVer {
		fmt.Println(version)
		return
	}
	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	slog.SetDefault(slog.New(redact.Handler(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))))

	store, err := state.Open(*dataDir)
	if err != nil {
		slog.Error("plex: the state file could not be opened", "dir", *dataDir, "err", err)
		os.Exit(1)
	}
	var vw, vh int
	if _, err := fmt.Sscanf(*videoSize, "%dx%d", &vw, &vh); err != nil || vw < 160 || vh < 120 {
		slog.Error("plex: -video-size is WIDTHxHEIGHT", "got", *videoSize)
		os.Exit(2)
	}

	id := plextv.NewIdentity(store.Get().ClientID, or(*name, "TECHO5"), version, *device)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// named is whether the player has its name: the one given with -name, or the DLNA renderer's once it
	// is found. Until then it is not offered to Plex apps: with DLNA off it could not play anything, and
	// it would be listed only as "TECHO5", which tells two devices apart no better than not at all.
	var named atomic.Bool
	named.Store(*name != "")
	hasAPI := os.Getenv(addonapi.EnvSocket) != ""
	rf := &rendererFinder{url: *renderer, hasVoice: hasAPI}
	go rf.run(ctx, func(n string) {
		if *name == "" {
			id.SetName(n)
		}
		named.Store(true)
	})

	player := companion.New(id, rf.get)
	player.VideoW, player.VideoH = vw, vh

	uris := func() []string {
		ip := netguard.InterfaceIPv4(*iface)
		if ip == nil {
			return nil
		}
		return []string{"http://" + net.JoinHostPort(ip.String(), strconv.Itoa(*port))}
	}
	account := plextv.NewClient(id)
	linker := plextv.NewLinker(account, store, uris)

	// Plex Media Servers on another subnet than the device's never hear multicast: they are
	// announced to by unicast too, those the account lists and those casts come from.
	peers := &gdm.Peers{}
	g := gdm.New(*iface, func() gdm.Info {
		if !named.Load() {
			return gdm.Info{}
		}
		return gdm.Info{Name: id.Name(), ClientID: id.ClientID(), Product: plextv.Product, Version: id.Version(),
			DeviceClass: plextv.DeviceClass, Port: *port, ProtocolVersion: companion.ProtocolVersion,
			Capabilities: companion.Capabilities}
	})
	g.Peers = peers.List
	// The server's own token for a cast's server: from a linked account that has the server and lists
	// that address for it. Every account is asked at once, under one deadline, and the answer (a miss
	// too) is kept a minute, so casts and track changes don't each cost a round of plex.tv calls.
	tokens := &serverTokens{m: map[string]serverToken{}}
	player.ServerToken = func(ctx context.Context, machine, host string) string {
		if machine == "" {
			return ""
		}
		accts := store.Get().Tokens()
		// The linked accounts are part of the key: a link or an unlink asks again.
		key := machine + "|" + strings.ToLower(host) + "|" + strings.Join(accts, ",")
		if access, ok := tokens.get(key); ok {
			return access
		}
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		type answer struct {
			access string
			failed bool // plex.tv did not answer: not a "no"
		}
		found := make(chan answer, len(accts))
		for _, token := range accts {
			go func() {
				access, hosts, err := account.ServerAccess(cctx, token, machine)
				switch {
				case err != nil:
					found <- answer{failed: true}
				case !slices.Contains(hosts, strings.ToLower(host)):
					found <- answer{}
				default:
					found <- answer{access: access}
				}
			}()
		}
		access, failed := "", false
		for range accts {
			a := <-found
			if a.access != "" {
				access = a.access
				break
			}
			failed = failed || a.failed
		}
		// A token is kept; a "no" only when every account answered it, so a plex.tv blip isn't
		// remembered as no server.
		if access != "" || !failed {
			tokens.put(key, access)
		}
		if access == "" {
			slog.Debug("plex: no linked account lists that server at that address", "unanswered", failed)
		}
		return access
	}
	player.OnServer = func(ip net.IP) {
		if peers.Saw(ip) {
			g.Announce()
		}
	}

	var wg sync.WaitGroup
	run := func(fn func()) {
		wg.Add(1)
		go func() { defer wg.Done(); fn() }()
	}
	run(func() {
		if err := player.Serve(ctx, ":"+strconv.Itoa(*port)); err != nil {
			slog.Error("plex: the Companion server stopped", "err", err)
			stop()
		}
	})
	run(func() { player.Run(ctx) })
	run(func() { g.Run(ctx) })
	run(func() { serversLoop(ctx, account, store, peers, g.Announce) })
	// The renderer's events: Next and Previous on the device's own screen, and state changes sooner.
	events := &dlna.Events{URL: rf.eventURL, On: player.Event}
	run(func() {
		if err := events.Run(ctx); err != nil {
			slog.Warn("plex: the renderer's events cannot be listened for", "err", err)
		}
	})
	// Voice: only when TECHO5 started the add-on with its API (addon.json's "api": 1, on a TECHO5 that
	// has it). Without, the add-on is the player it always was.
	var v *voice.Voice
	if hasAPI {
		media := &voice.Media{}
		v = voice.New(player, media, func() string { return store.Get().Primary().Token }, account.Servers, netguard.Client(30*time.Second))
		run(func() { v.Run(ctx) })
		run(func() { v.Serve(ctx, "", media) })
	}
	if *pagePort > 0 {
		playing := func() (string, string) {
			if t, st := player.Busy(); t != "" {
				return t, st
			}
			if v != nil {
				return v.Busy()
			}
			return "", ""
		}
		page := linkpage.New(linker, id.Name, rf.problem, playing)
		run(func() {
			slog.Info("plex: link page on", "port", *pagePort)
			if err := page.Serve(ctx, ":"+strconv.Itoa(*pagePort)); err != nil {
				slog.Error("plex: the link page stopped", "err", err)
			}
		})
	}
	run(func() { registerLoop(ctx, linker, uris) })
	run(func() { sockets(ctx, store, id.ClientID(), player.Handler()) })

	st := store.Get()
	if st.Linked() {
		slog.Info("plex: started", "version", version, "linked", len(st.Accounts), "user", st.Primary().User)
	} else {
		slog.Info("plex: started, not linked: open the link page to link an account", "version", version,
			"page", pageAddr(*iface, *pagePort))
	}
	<-ctx.Done()
	wg.Wait()
}

// registerLoop tells the account where the player is at start, when the address changes, and every
// hour (the account forgets connections it has not heard of for a while).
func registerLoop(ctx context.Context, l *plextv.Linker, uris func() []string) {
	last, linked, at := "", false, time.Time{}
	for {
		cur := fmt.Sprint(uris())
		now := l.Store.Get().Linked()
		if now && (cur != last || !linked || time.Since(at) > time.Hour) {
			l.Register(ctx)
			at = time.Now()
		}
		last, linked = cur, now
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
	}
}

// serverTokens are the server tokens found for casts, by server and address, for a minute.
type serverTokens struct {
	mu sync.Mutex
	m  map[string]serverToken
}

type serverToken struct {
	access string
	at     time.Time
}

const serverTokenFor = time.Minute

func (t *serverTokens) get(key string) (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.m[key]
	if !ok || time.Since(e.at) > serverTokenFor {
		return "", false
	}
	return e.access, true
}

func (t *serverTokens) put(key, access string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.m) >= 64 { // casts name their server: a bound, the stale ones going first
		for k, e := range t.m {
			if time.Since(e.at) > serverTokenFor {
				delete(t.m, k)
			}
		}
		if len(t.m) >= 64 {
			clear(t.m)
		}
	}
	t.m[key] = serverToken{access: access, at: time.Now()}
}

// sockets keeps one plex.tv socket open for every linked account (each account's apps send their
// player commands down their own), opening one on a link and closing it on an unlink.
func sockets(ctx context.Context, store *state.Store, clientID string, handler http.Handler) {
	open := map[string]context.CancelFunc{} // by token
	defer func() {
		for _, stop := range open {
			stop()
		}
	}()
	for {
		want := map[string]state.Account{}
		for _, a := range store.Get().Accounts {
			if a.Token != "" && a.UserID != "" {
				want[a.Token] = a
			}
		}
		for token, stop := range open {
			if _, ok := want[token]; !ok {
				stop()
				delete(open, token)
			}
		}
		for token, a := range want {
			if _, ok := open[token]; ok {
				continue
			}
			sctx, stop := context.WithCancel(ctx)
			open[token] = stop
			a := a
			go pubsub.Run(sctx, func() (string, string, string) { return a.UserID, clientID, a.Token }, handler)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

// serversLoop learns the Plex Media Servers the linked accounts list (their local addresses), on a
// link and every ten minutes, and forgets them on unlink.
func serversLoop(ctx context.Context, c *plextv.Client, store *state.Store, peers *gdm.Peers, announce func()) {
	last, at := "", time.Time{}
	lists := map[string][]net.IP{} // each account's last good list, kept while plex.tv doesn't answer
	for {
		tokens := store.Get().Tokens()
		key := strings.Join(tokens, "\x00")
		switch {
		case len(tokens) == 0:
			last = ""
			if peers.SetAccount(nil) {
				announce()
			}
		case key != last || time.Since(at) >= 10*time.Minute:
			at, last = time.Now(), key
			var ips []net.IP
			var err error
			for _, token := range tokens {
				cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
				got, e := c.LocalServers(cctx, token)
				cancel()
				if e != nil {
					err = e
					got = lists[token] // its last good list meanwhile
				} else {
					lists[token] = got
				}
				for _, ip := range got {
					if !slices.ContainsFunc(ips, ip.Equal) {
						ips = append(ips, ip)
					}
				}
			}
			for token := range lists {
				if !slices.Contains(tokens, token) {
					delete(lists, token)
				}
			}
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				slog.Warn("plex: an account's servers could not be listed", "err", err)
				at = time.Now().Add(-9 * time.Minute) // again in a minute
				if len(ips) == 0 {
					break
				}
			}
			slog.Debug("plex: the account's servers", "local", len(ips))
			if peers.SetAccount(ips) {
				announce()
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
	}
}

func pageAddr(iface string, port int) string {
	ip := netguard.InterfaceIPv4(iface)
	if ip == nil || port == 0 {
		return ""
	}
	return "http://" + net.JoinHostPort(ip.String(), strconv.Itoa(port)) + "/"
}

// rendererFinder looks for the device's DLNA renderer until it answers, and again whenever a call to
// it fails to connect (TECHO5 restarting, DLNA turned off and on).
type rendererFinder struct {
	url      string
	hasVoice bool

	mu  sync.Mutex
	r   *dlna.Renderer
	why string
}

func (f *rendererFinder) get() companion.Renderer {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.r == nil {
		return nil
	}
	return f.r
}

// eventURL is the renderer's AVTransport event URL, "" while it is not found.
func (f *rendererFinder) eventURL() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.r == nil {
		return ""
	}
	return f.r.AVTEvents
}

// problem is "" while the renderer is found, else what the owner should do.
func (f *rendererFinder) problem() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.r != nil {
		return ""
	}
	if f.why == "" {
		return "Looking for the device's DLNA renderer…"
	}
	if f.hasVoice {
		return "Casting from Plex apps needs the device's DLNA renderer (voice does not): turn on DLNA in TECHO5 (and, on a device with a screen, Video and DLNA video for cast films). " + f.why
	}
	return "The device's DLNA renderer is not answering: turn on DLNA in TECHO5 (and, on a device with a screen, Video and DLNA video for films). " + f.why
}

func (f *rendererFinder) run(ctx context.Context, named func(string)) {
	for {
		dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		r, err := dlna.Discover(dctx, nil, f.url)
		cancel()
		f.mu.Lock()
		had := f.r != nil
		if err != nil {
			f.r, f.why = nil, err.Error()
		} else {
			f.r, f.why = r, ""
		}
		f.mu.Unlock()
		switch {
		case err != nil && had:
			slog.Warn("plex: the DLNA renderer went away", "err", err)
		case err != nil:
			slog.Debug("plex: the DLNA renderer was not found", "err", err)
		case !had:
			slog.Info("plex: DLNA renderer found", "name", r.Name)
			named(r.Name)
		}
		wait := time.Minute
		if err != nil {
			wait = 10 * time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func or(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
