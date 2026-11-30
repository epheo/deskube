/*
Copyright 2025 Thibaut Lapierre.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// The door is DeskuBe's portal for people: they sign in, claim, start,
// stop and open their desktops, which play in the browser. It reads as
// its own ServiceAccount and writes only with each person's token.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/cmd/door/internal/auth"
	"github.com/epheo/deskube/cmd/door/internal/desks"
	"github.com/epheo/deskube/cmd/door/internal/play"
	"github.com/epheo/deskube/cmd/door/internal/web"
)

type options struct {
	listen, tlsCert, tlsKey     string
	publicURL, title            string
	servedFrom, namespaces      string
	secretFile                  string
	paste                       string
	maxAge, rightsTTL, recheck  time.Duration
	playTTL, playMax, pairLimit time.Duration

	oauthID, oauthSecretFile, oauthScopes, oauthCA, oauthLabel        string
	oidcIssuer, oidcID, oidcSecretFile, oidcScopes, oidcCA, oidcLabel string
}

func main() {
	var o options
	flag.StringVar(&o.listen, "listen", ":8080", "Address to serve on.")
	flag.StringVar(&o.tlsCert, "tls-cert-file", "", "Serve HTTPS with this certificate; plain HTTP when empty.")
	flag.StringVar(&o.tlsKey, "tls-key-file", "", "The certificate's key.")
	flag.StringVar(&o.publicURL, "public-url", "",
		"The door's address as browsers use it, https://desks.example.com. Needed by a sign-in flow.")
	flag.StringVar(&o.title, "title", "DeskuBe", "The name the door's pages carry.")
	flag.StringVar(&o.servedFrom, "served-from", "",
		"Secret, <namespace>/<name>, the manager writes the namespaces the door serves into: the door follows it "+
			"as it changes.")
	flag.StringVar(&o.namespaces, "namespaces", "",
		"Comma separated namespaces whose pools and desktops the door serves, fixed: for development, in place "+
			"of --served-from.")
	flag.StringVar(&o.secretFile, "secret-file", "",
		"File of 32 bytes or more that keys the session cookie, CSRF tokens and links. Random when empty.")
	flag.StringVar(&o.paste, "paste-token", "auto",
		"Offer signing in with a pasted token, for admins and tests: true, false, or auto, on only when no "+
			"sign-in flow is set.")
	flag.DurationVar(&o.maxAge, "session-max-age", 12*time.Hour, "Longest a sign-in lasts, renewed or not.")
	flag.DurationVar(&o.rightsTTL, "rights-ttl", 15*time.Second,
		"How long the apiserver's answer on a person's right is kept: a revoked binding shows within it.")
	flag.DurationVar(&o.recheck, "recheck", 30*time.Second,
		"How often a person with an open desktop is asked again whether they may get it.")
	flag.DurationVar(&o.playTTL, "play-ttl", 3*time.Minute,
		"How long a link to a desktop holds without its player page asking to keep it.")
	flag.DurationVar(&o.playMax, "play-max", 12*time.Hour, "Longest a link to a desktop holds, kept or not.")
	flag.DurationVar(&o.pairLimit, "pair-timeout", 2*time.Minute, "Longest the door waits for a bridge to pair.")
	flag.StringVar(&o.oauthID, "oauth-client-id", "",
		"OAuthClient the door signs in with, at the OAuth server the apiserver names. Off when empty.")
	flag.StringVar(&o.oauthSecretFile, "oauth-client-secret-file", "", "File holding the OAuthClient's secret.")
	flag.StringVar(&o.oauthScopes, "oauth-scopes", "user:full", "Comma separated scopes the OAuth token asks for.")
	flag.StringVar(&o.oauthCA, "oauth-ca-file", "", "CA of the OAuth server's endpoints, when not in the system pool.")
	flag.StringVar(&o.oauthLabel, "oauth-label", "Sign in with OpenShift", "The OAuth sign-in button.")
	flag.StringVar(&o.oidcIssuer, "oidc-issuer", "",
		"OIDC issuer whose ID tokens the apiserver trusts, exactly as it names itself. Off when empty.")
	flag.StringVar(&o.oidcID, "oidc-client-id", "", "The door's client at the issuer, the audience the apiserver expects.")
	flag.StringVar(&o.oidcSecretFile, "oidc-client-secret-file", "",
		"File holding the client's secret; empty for a public client.")
	flag.StringVar(&o.oidcScopes, "oidc-scopes", "openid,profile,email,offline_access",
		"Comma separated scopes; offline_access asks for a refresh token.")
	flag.StringVar(&o.oidcCA, "oidc-ca-file", "", "CA of the issuer, when not in the system pool.")
	flag.StringVar(&o.oidcLabel, "oidc-label", "Sign in", "The OIDC sign-in button.")
	flag.Parse()
	if err := run(o); err != nil {
		log.Fatalf("door: %v", err)
	}
}

func readSecret(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	b, err := os.ReadFile(path)
	return strings.TrimSpace(string(b)), err
}

func split(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func flows(o options, public *url.URL, kube kubernetes.Interface) ([]*auth.Flow, error) {
	var out []*auth.Flow
	if o.oauthID == "" && o.oidcIssuer == "" {
		return nil, nil
	}
	if public == nil {
		return nil, errors.New("a sign-in flow needs --public-url")
	}
	redirect := strings.TrimSuffix(public.String(), "/") + "/auth/callback"
	if o.oauthID != "" {
		secret, err := readSecret(o.oauthSecretFile)
		if err != nil {
			return nil, err
		}
		f, err := auth.NewOAuth(auth.FlowConfig{
			ClientID: o.oauthID, ClientSecret: secret, RedirectURL: redirect,
			Scopes: split(o.oauthScopes), Label: o.oauthLabel, CAFile: o.oauthCA,
		}, func(ctx context.Context) ([]byte, error) {
			return kube.Discovery().RESTClient().Get().AbsPath("/.well-known/oauth-authorization-server").DoRaw(ctx)
		})
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	if o.oidcIssuer != "" {
		secret, err := readSecret(o.oidcSecretFile)
		if err != nil {
			return nil, err
		}
		f, err := auth.NewOIDC(o.oidcIssuer, auth.FlowConfig{
			ClientID: o.oidcID, ClientSecret: secret, RedirectURL: redirect,
			Scopes: split(o.oidcScopes), Label: o.oidcLabel, CAFile: o.oidcCA,
		})
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, nil
}

func run(o options) error {
	// controller-runtime warns, with a stack, on each client made before a
	// logger is set: a client per person filled the log with them.
	ctrl.SetLogger(zap.New(zap.UseDevMode(false)))
	namespaces := split(o.namespaces)
	if (o.servedFrom == "") == (len(namespaces) == 0) {
		return errors.New("set --served-from, or --namespaces with one namespace or more, not both")
	}
	var servedFrom types.NamespacedName
	if o.servedFrom != "" {
		ns, name, ok := strings.Cut(o.servedFrom, "/")
		if !ok || ns == "" || name == "" {
			return fmt.Errorf("--served-from %q is no <namespace>/<name>", o.servedFrom)
		}
		servedFrom = types.NamespacedName{Namespace: ns, Name: name}
	}
	var public *url.URL
	if o.publicURL != "" {
		u, err := url.Parse(o.publicURL)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return fmt.Errorf("--public-url %q is no URL", o.publicURL)
		}
		public = u
	}
	secret := auth.RandomSecret()
	if o.secretFile != "" {
		b, err := os.ReadFile(o.secretFile)
		if err != nil {
			return err
		}
		secret = b
	}
	keys, err := auth.NewKeys(secret)
	if err != nil {
		return err
	}

	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(vdiv1alpha1.AddToScheme(scheme))
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	fl, err := flows(o, public, kube)
	if err != nil {
		return err
	}
	var paste bool
	switch o.paste {
	case "auto":
		paste = len(fl) == 0
	case "true", "false":
		paste = o.paste == "true"
	default:
		return fmt.Errorf("--paste-token is true, false or auto, not %q", o.paste)
	}
	// A budget each: sign-ins nobody vouches for yet must not starve the
	// renewals of people signed in, and a pasted token is the cheapest
	// thing to spray.
	store := auth.NewStore(keys, auth.NewSelfSubjectReviews(cfg, 20, 40), o.maxAge)
	d, err := desks.New(cfg, scheme, namespaces, o.rightsTTL)
	if err != nil {
		return err
	}
	hub := play.NewHub(play.Config{
		Key: keys.Capability, Store: store, Desktops: d,
		Bridge:    &play.Bridges{Client: &http.Client{}, Slices: d.Slice},
		Clipboard: &play.Clipboards{Client: &http.Client{}, Slices: d.Slice},
		TTL:       o.playTTL, Ceiling: o.playMax, Recheck: o.recheck, PairTimeout: o.pairLimit,
	})
	if err := d.OnDesktop(hub.DesktopChanged); err != nil {
		return err
	}
	d.OnUnserved(hub.NamespaceGone)
	srv, err := web.New(web.Config{
		Title: o.title, Keys: keys, Store: store, Desks: d, Hub: hub,
		Reviewer: auth.NewSelfSubjectReviews(cfg, 20, 40), PasteReviewer: auth.NewSelfSubjectReviews(cfg, 2, 5),
		Flows: fl, Paste: paste, PublicURL: public,
	})
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		if err := d.Start(ctx); err != nil {
			log.Printf("door: cache: %v", err)
			stop()
		}
	}()
	if o.servedFrom != "" {
		go d.Follow(ctx, servedFrom)
	}
	// A namespace the door may not read yet does not hold the others up.
	d.Settle(ctx, 30*time.Second)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	go hub.Run(ctx)

	// No ReadTimeout or WriteTimeout here: they would cut every stream.
	// The pages set their own deadlines; /play's streams end with their
	// links.
	server := &http.Server{
		Addr: o.listen, Handler: srv, ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 64 << 10,
		// HTTP/1.1 only: a WebSocket the browser sent over HTTP/2 could
		// not be relayed, and HTTP/2's stream resets are an attack surface
		// the door does not need.
		TLSNextProto: map[string]func(*http.Server, *tls.Conn, http.Handler){},
	}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = server.Shutdown(sctx)
	}()
	log.Printf("door: serving %s on %s", strings.Join(d.Namespaces(), ","), o.listen)
	if o.tlsCert != "" {
		err = server.ListenAndServeTLS(o.tlsCert, o.tlsKey)
	} else {
		err = server.ListenAndServe()
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
