package cli

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"go.klarlabs.de/kiln/internal/infrastructure/envconfig"
	"go.klarlabs.de/kiln/internal/infrastructure/github"
)

// manifestFlowLimit is GitHub's bound on the whole manifest flow.
const manifestFlowLimit = time.Hour

// runApp dispatches `kiln app <subcommand>`.
func runApp(ctx context.Context, args []string, io IO) error {
	if len(args) == 0 || args[0] != "create" {
		io.errf("usage: kiln app create --key-file PATH [--org ORG] [--name NAME] [--no-browser]\n")
		return wrapExit(ExitUsage, errors.New("kiln app: the only subcommand is create"))
	}
	fs := newFlagSet("app create", io)
	org := fs.String("org", "", "register the App for this organization (default: your own account)")
	name := fs.String("name", "", "the App's name (default kiln-<org>; editable on GitHub's page)")
	keyFile := fs.String("key-file", "", "where to write the App's private key (must not exist)")
	noBrowser := fs.Bool("no-browser", false, "print the local URL instead of opening it")
	if err := fs.Parse(args[1:]); err != nil {
		return wrapExit(ExitUsage, err)
	}
	if *keyFile == "" {
		return failWith(ExitUsage, "kiln app create: --key-file is required; GitHub shows the key once")
	}
	flow := appFlow{Org: *org, Name: *name, KeyFile: *keyFile}
	if !*noBrowser {
		flow.Open = openBrowser
	}
	return flow.run(ctx, io)
}

// appFlow registers a GitHub App for kiln through GitHub's manifest flow.
//
// A page on 127.0.0.1 posts the manifest to GitHub from the operator's
// browser, where they are signed in; GitHub redirects back to the same
// listener with a one-time code, which is exchanged for the App's id and
// private key. Nothing but the browser and this process ever holds the code,
// and the key goes from GitHub's response into a 0600 file.
type appFlow struct {
	Org, Name, KeyFile string
	// WebBase and APIBase are GitHub's web and API roots.
	WebBase, APIBase string
	HTTP             *http.Client
	// Open shows the local page; nil only prints its URL.
	Open func(url string) error
	// Listening is told the local page's URL once it is served.
	Listening func(url string)
}

func (f appFlow) run(ctx context.Context, io IO) error {
	keyFile, err := checkKeyPath(f.KeyFile)
	if err != nil {
		return wrapExit(ExitConfig, err)
	}
	state, err := newState()
	if err != nil {
		return wrapExit(ExitError, err)
	}

	// Loopback only: the code that arrives here is, for an hour, worth an App.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return wrapExit(ExitError, fmt.Errorf("kiln app: listen on 127.0.0.1: %w", err))
	}
	host := ln.Addr().String()
	base := "http://" + host + "/"

	ctx, cancel := context.WithTimeout(ctx, manifestFlowLimit)
	defer cancel()

	r := &receiver{
		flow:     f,
		host:     host,
		state:    state,
		keyFile:  keyFile,
		manifest: github.KilnManifest(f.Org, f.Name, base+"callback"),
		formURL:  github.ManifestFormURL(f.WebBase, f.Org, state),
		done:     make(chan appResult, 1),
	}
	srv := &http.Server{Handler: r, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	defer func() {
		shutdown, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_ = srv.Shutdown(shutdown)
	}()

	io.printf("Open %s in a browser signed in to GitHub, and create the App there.\n", base)
	if f.Open != nil {
		if err := f.Open(base); err != nil {
			io.errf("kiln app: could not open a browser (%v); open the URL above yourself\n", err)
		}
	}
	if f.Listening != nil {
		f.Listening(base)
	}

	select {
	case <-ctx.Done():
		return wrapExit(ExitError, fmt.Errorf("kiln app: no App was created: %w", ctx.Err()))
	case res := <-r.done:
		if res.err != nil {
			return wrapExit(ExitError, res.err)
		}
		io.printf("\nCreated %s. Its private key is in %s (0600); GitHub will not show it again.\n\n", res.app.Slug, keyFile)
		io.printf("%s=%d\n", envconfig.VarGitHubAppID, res.app.ID)
		io.printf("%s=%s\n", envconfig.VarGitHubAppKeyFile, keyFile)
		io.printf("\nNow install it on the repositories kiln watches:\n  %s\n", res.app.InstallURL())
		io.print("Then set the two lines above where the box reads its environment, and run kiln box install again.\n")
		return nil
	}
}

// checkKeyPath refuses a key path before anything is registered: GitHub shows
// the key once, so a path that cannot take it would cost the App.
func checkKeyPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("kiln app: key file %s: %w", path, err)
	}
	if _, err := os.Lstat(abs); err == nil {
		return "", fmt.Errorf("kiln app: %s exists; choose a new path, kiln will not overwrite a key", abs)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("kiln app: key file: %w", err)
	}
	dir, err := os.Stat(filepath.Dir(abs))
	if err != nil || !dir.IsDir() {
		return "", fmt.Errorf("kiln app: the directory for %s does not exist", abs)
	}
	return abs, nil
}

func newState() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("kiln app: random state: %w", err)
	}
	return hex.EncodeToString(b), nil
}

type appResult struct {
	app github.CreatedApp
	err error
}

// receiver serves the page that posts the manifest, and the callback.
type receiver struct {
	flow     appFlow
	host     string
	state    string
	keyFile  string
	manifest github.AppManifest
	formURL  string
	done     chan appResult

	once sync.Once
}

func (r *receiver) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Frame-Options", "DENY")
	// A page elsewhere in the browser can reach 127.0.0.1 under a name it
	// controls; only requests addressed to this listener are answered.
	if req.Host != r.host {
		http.Error(w, "wrong host", http.StatusMisdirectedRequest)
		return
	}
	if req.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	switch req.URL.Path {
	case "/":
		r.page(w)
	case "/callback":
		r.callback(w, req)
	default:
		http.NotFound(w, req)
	}
}

var manifestPage = template.Must(template.New("page").Parse(`<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8"><title>kiln: create a GitHub App</title></head>
<body>
<form id="manifest" method="post" action="{{.Action}}">
<input type="hidden" name="manifest" value="{{.Manifest}}">
<p>This registers a GitHub App named <strong>{{.Name}}</strong> for kiln{{if .Org}} in <strong>{{.Org}}</strong>{{end}}.</p>
<button type="submit">Continue to GitHub</button>
</form>
<script>document.getElementById("manifest").submit()</script>
</body></html>
`))

func (r *receiver) page(w http.ResponseWriter) {
	manifest, err := json.Marshal(r.manifest)
	if err != nil {
		http.Error(w, "manifest", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = manifestPage.Execute(w, map[string]string{
		"Action":   r.formURL,
		"Manifest": string(manifest),
		"Name":     r.manifest.Name,
		"Org":      r.flow.Org,
	})
}

var donePage = template.Must(template.New("done").Parse(`<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8"><title>kiln: App created</title></head>
<body>
<p>{{.Slug}} is registered and its key is saved. Install it on the repositories kiln watches:</p>
<p><a href="{{.Install}}">{{.Install}}</a></p>
<p>The rest is in your terminal.</p>
</body></html>
`))

func (r *receiver) callback(w http.ResponseWriter, req *http.Request) {
	q := req.URL.Query()
	if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(r.state)) != 1 {
		// Not ours: exchanging this code would register an App somebody else
		// described. The flow keeps waiting for its own redirect.
		http.Error(w, "this redirect was not started by this kiln", http.StatusBadRequest)
		return
	}
	first := false
	r.once.Do(func() { first = true })
	if !first {
		http.Error(w, "this App has already been created", http.StatusGone)
		return
	}

	app, err := github.ConvertManifest(req.Context(), r.flow.HTTP, r.flow.APIBase, q.Get("code"))
	if err == nil {
		err = writeKey(r.keyFile, app)
	}
	r.done <- appResult{app: app, err: err}
	if err != nil {
		http.Error(w, "kiln could not finish; see the terminal", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = donePage.Execute(w, map[string]string{"Slug": app.Slug, "Install": app.InstallURL()})
}

// writeKey puts the App's key in a new 0600 file, and nowhere else.
func writeKey(path string, app github.CreatedApp) error {
	lost := fmt.Sprintf("generate a new private key at %s/edit (Private keys) and save it there yourself", app.HTMLURL)
	if block, _ := pem.Decode([]byte(app.PEM)); block == nil {
		return fmt.Errorf("kiln app: GitHub's response held no PEM key; %s", lost)
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("kiln app: write the key: %w; %s", err, lost)
	}
	// Explicit, so the mode does not depend on the umask.
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return fmt.Errorf("kiln app: chmod the key: %w", err)
	}
	if _, err := file.WriteString(app.PEM); err != nil {
		_ = file.Close()
		return fmt.Errorf("kiln app: write the key: %w; %s", err, lost)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("kiln app: write the key: %w; %s", err, lost)
	}
	return nil
}

// openBrowser shows url in the desktop's browser.
func openBrowser(url string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	return cmd.Start()
}
