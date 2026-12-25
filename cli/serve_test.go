package cli_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lesomnus/z"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/lesomnus/payday/auth"

	app "github.com/lesomnus/page"
	"github.com/lesomnus/page/cli"
	"github.com/lesomnus/page/cmd"
)

// scaffold is the SQL scaffold on a database of its own, with a tenant, a
// holder in it, and the configuration it is served with.
func scaffold(t *testing.T) (*cmd.Server, cmd.Config) {
	t.Helper()
	ctx := context.Background()

	var c cmd.Config
	c.Db.Driver = "sqlite3"
	c.Db.Dsn = "file:" + filepath.Join(t.TempDir(), "page.db") + "?_pragma=foreign_keys(1)"
	c.Watch.Broker = "memory"
	c.Spin.Lease = "local"
	s, err := cmd.Build(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	s.Auth = auth.Plain()
	if err := cli.Migrate(ctx, s); err != nil {
		t.Fatal(err)
	}
	tenant, err := s.Ungated.Tenant().Add(ctx, app.TenantAddRequest_builder{Alias: "acme"}.Build())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Ungated.Holder().Add(ctx, app.HolderAddRequest_builder{
		Tenant: app.TenantRef_builder{Id: tenant.GetId()}.Build(),
		Alias:  "admin",
	}.Build()); err != nil {
		t.Fatal(err)
	}
	return s, c
}

// serve answers on a loopback address until stop is called, which answers with
// what Serve returned.
func serve(t *testing.T, s *cmd.Server, c cmd.Config) (addr string, stop func() error) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, c, l) }()
	t.Cleanup(cancel)
	return l.Addr().String(), func() error {
		cancel()
		select {
		case err := <-done:
			return err
		case <-time.After(cmd.Stop.Limit() + 2*time.Second):
			return errors.New("still serving past cmd.Stop.Limit")
		}
	}
}

// A Watch never ends on its own, and the server stops all the same: what is
// open when the grace is over is cut.
func TestAStopCutsAWatch(t *testing.T) {
	s, c := scaffold(t)
	addr, stop := serve(t, s, c)

	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(metadata.AppendToOutgoingContext(context.Background(), "authorization", "Plain @acme/admin"), 30*time.Second)
	defer cancel()
	things := app.NewThingServiceClient(conn)
	thing, err := things.Add(ctx, app.ThingAddRequest_builder{
		Tenant: app.TenantRef_builder{Alias: z.Ptr("acme")}.Build(),
		Alias:  "arm-01",
	}.Build())
	if err != nil {
		t.Fatal(err)
	}
	watch, err := things.Watch(ctx, app.ThingWatchRequest_builder{
		Filters: []*app.ThingFilter{app.ThingFilter_builder{Ref: app.ThingRef_builder{Id: thing.GetId()}.Build()}.Build()},
	}.Build())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := watch.Recv(); err != nil {
		t.Fatalf("watch: %v", err)
	}

	if err := stop(); err != nil {
		t.Fatalf("stop with a Watch open: %v", err)
	}
	for err == nil {
		_, err = watch.Recv()
	}
	if status.Code(err) == codes.DeadlineExceeded {
		t.Errorf("the Watch was not cut: %v", err)
	}
}

// Closing the server ends what is subscribed to its Watch.
func TestCloseClosesTheWatch(t *testing.T) {
	s, _ := scaffold(t)
	events, cancel := s.Watch.Subscribe()
	defer cancel()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case _, open := <-events:
		if open {
			t.Error("an event from a closed server")
		}
	case <-time.After(5 * time.Second):
		t.Error("the subscription outlived its server")
	}
}

// server.tls holds the browser's listener as it holds the gRPC one, client
// certificates included.
func TestTheHttpListenerServesTls(t *testing.T) {
	s, c := scaffold(t)

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	crt := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, IsCA: true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, crt, crt, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPem := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPem := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})
	dir := t.TempDir()
	crtFile, keyFile := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	if err := errors.Join(
		os.WriteFile(crtFile, certPem, 0o600),
		os.WriteFile(keyFile, keyPem, 0o600),
		c.Server.Tls.Cert.SetFile(crtFile),
		c.Server.Tls.Key.SetFile(keyFile),
		c.Server.Tls.ClientCA.SetFile(crtFile),
	); err != nil {
		t.Fatal(err)
	}
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c.Server.Http.Addr, c.Server.Http.AllowWeb = free.Addr().String(), true
	free.Close()

	_, stop := serve(t, s, c)
	defer func() {
		if err := stop(); err != nil {
			t.Errorf("stop: %v", err)
		}
	}()

	call := func(scheme string, conf *tls.Config) (int, string, error) {
		client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: conf, DisableKeepAlives: true}}
		req, err := http.NewRequest(http.MethodPost, scheme+"://"+c.Server.Http.Addr+"/app.ThingService/List", strings.NewReader("{}"))
		if err != nil {
			return 0, "", err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Connect-Protocol-Version", "1")
		req.Header.Set("Authorization", "Plain @acme/admin")
		res, err := client.Do(req)
		if err != nil {
			return 0, "", err
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		return res.StatusCode, string(body), err
	}

	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(certPem)
	pair, err := tls.X509KeyPair(certPem, keyPem)
	if err != nil {
		t.Fatal(err)
	}
	var code int
	var body string
	for range 100 {
		code, body, err = call("https", &tls.Config{RootCAs: roots, Certificates: []tls.Certificate{pair}})
		var refused *net.OpError
		if !errors.As(err, &refused) || refused.Op != "dial" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil || code != http.StatusOK {
		t.Fatalf("over TLS: %d %s %v", code, body, err)
	}
	if code, body, err := call("https", &tls.Config{RootCAs: roots}); err == nil {
		t.Errorf("answered a client with no certificate: %d %s", code, body)
	}
	if code, body, err := call("http", nil); err == nil && code == http.StatusOK {
		t.Errorf("answered in plain text beside a certificate: %s", body)
	}
}
