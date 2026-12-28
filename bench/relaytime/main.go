// Command relaytime times a phone's connect through the passthrough relay,
// step by step, the way the app opens one: TCP, then TLS to the host (which
// waits on the relay asking the host to dial back), then the app's own round
// trips after TLS (the WebSocket upgrade, then the challenge and hello; one
// when the hello rides the upgrade).
//
//	go run ./bench/relaytime                       # an in-process relay, no delay
//	go run ./bench/relaytime -phone-rtt 40ms -host-rtt 25ms
//	go run ./bench/relaytime -relay h.repogo.app:443   # the live relay
//
// A throwaway host links to the relay from this process, so nothing is paired
// and no real host is touched. With no -relay, the relay runs here too, and
// -phone-rtt and -host-rtt add that much delay to each side's path to it.
package main

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/passthrough"
)

const localName = "relay.test"

// options are the bench's flags.
type options struct {
	relay             string
	runs              int
	appTrips          int
	spares            int
	phoneRTT, hostRTT time.Duration
	gap               time.Duration
	each              bool
	early             bool
}

func main() {
	var o options
	flag.StringVar(&o.relay, "relay", "", "a deployed relay, host:port; empty runs one here")
	flag.IntVar(&o.runs, "n", 20, "connects to time")
	flag.IntVar(&o.appTrips, "app-trips", 2, "round trips after TLS (the app's upgrade and hello)")
	flag.DurationVar(&o.phoneRTT, "phone-rtt", 0, "local relay: added round trip on the phone's side")
	flag.DurationVar(&o.hostRTT, "host-rtt", 0, "local relay: added round trip on the host's side")
	flag.IntVar(&o.spares, "spares", 2, "spare streams the host holds at the relay; 0 dials back every time")
	flag.DurationVar(&o.gap, "gap", 200*time.Millisecond, "pause between connects, as a phone's")
	flag.BoolVar(&o.early, "early-hello", true, "local relay: send the ClientHello with a spare's ok (Relay.EarlyHello)")
	flag.BoolVar(&o.each, "each", false, "print every connect")
	flag.Parse()
	if err := run(o); err != nil {
		fmt.Fprintln(os.Stderr, "FAIL:", err)
		os.Exit(1)
	}
}

func run(o options) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))

	name := localName
	phoneAddr, hostAddr := o.relay, o.relay
	var linkTLS *tls.Config
	if o.relay == "" {
		var err error
		phoneAddr, hostAddr, linkTLS, err = localRelay(ctx, quiet, o)
		if err != nil {
			return err
		}
	} else {
		name, _, _ = net.SplitHostPort(o.relay)
		linkTLS = &tls.Config{ServerName: name, MinVersion: tls.VersionTLS13}
	}

	host, err := device.Generate()
	if err != nil {
		return err
	}
	cert, pin, err := selfSigned("repogo host")
	if err != nil {
		return err
	}
	l := passthrough.Listen(ctx, &passthrough.Listener{
		RelayAddr: hostAddr, Identity: host, IdleTimeout: time.Minute, Log: quiet, LinkTLS: linkTLS, Spares: o.spares,
	})
	defer l.Close()
	// Stamps when each phone stream reaches the host, after the dial-back.
	arrived := make(chan time.Time, o.runs)
	stamped := &stampListener{Listener: l, at: arrived}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	})}
	go server.Serve(tls.NewListener(stamped, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}))
	defer server.Close()
	deadline := time.Now().Add(15 * time.Second)
	for !l.Linked() {
		if time.Now().After(deadline) {
			return errors.New("the host never linked")
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Let the spares open before the first connect.
	time.Sleep(time.Second)

	target := string(host.ID) + "." + name
	fmt.Printf("relay %s, host %s, %d connects, %d app round trips, %d spares\n", relayName(o), host.ID[:8], o.runs, o.appTrips, o.spares)
	var tcp, dialBack, tlsDone, total []time.Duration
	trips := make([][]time.Duration, o.appTrips)
	for i := range o.runs {
		start := time.Now()
		raw, err := net.DialTimeout("tcp", phoneAddr, 10*time.Second)
		if err != nil {
			return err
		}
		tcpAt := time.Now()
		conn := tls.Client(raw, pinned(target, pin))
		if err := conn.HandshakeContext(ctx); err != nil {
			raw.Close()
			return fmt.Errorf("connect %d: %w", i, err)
		}
		tlsAt := time.Now()
		reader := bufio.NewReader(conn)
		for j := range o.appTrips {
			t0 := time.Now()
			if err := roundTrip(conn, reader, target); err != nil {
				conn.Close()
				return err
			}
			trips[j] = append(trips[j], time.Since(t0))
		}
		end := time.Now()
		conn.Close()
		// A gap between connects, so the used spare is replaced.
		time.Sleep(o.gap)
		var hostAt time.Time
		select {
		case hostAt = <-arrived:
		case <-time.After(time.Second):
		}
		if o.each {
			fmt.Printf("%s #%02d tls %4d  total %4d\n", time.Now().Format("15:04:05.000"), i, tlsAt.Sub(start).Milliseconds(), end.Sub(start).Milliseconds())
		}
		tcp = append(tcp, tcpAt.Sub(start))
		dialBack = append(dialBack, hostAt.Sub(tcpAt))
		tlsDone = append(tlsDone, tlsAt.Sub(start))
		total = append(total, end.Sub(start))
	}
	fmt.Println("                         p50      p90      min")
	report("tcp to relay", tcp)
	report("relay → host dial-back", dialBack)
	report("tls done", tlsDone)
	for j, ds := range trips {
		report(fmt.Sprintf("  app trip %d", j+1), ds)
	}
	report("connected (app trips)", total)
	return nil
}

func roundTrip(conn *tls.Conn, reader *bufio.Reader, target string) error {
	if _, err := fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: %s\r\n\r\n", target); err != nil {
		return err
	}
	resp, err := http.ReadResponse(reader, nil)
	if err != nil {
		return err
	}
	_, err = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return err
}

func report(label string, ds []time.Duration) {
	s := slices.Clone(ds)
	slices.Sort(s)
	ms := func(d time.Duration) string { return fmt.Sprintf("%5.0f ms", float64(d.Microseconds())/1000) }
	fmt.Printf("%-24s %s %s %s\n", label, ms(s[len(s)/2]), ms(s[len(s)*9/10]), ms(s[0]))
}

func relayName(o options) string {
	if o.relay != "" {
		return o.relay
	}
	return fmt.Sprintf("in-process (phone rtt +%v, host rtt +%v)", o.phoneRTT, o.hostRTT)
}

func pinned(target string, pin [32]byte) *tls.Config {
	return &tls.Config{
		ServerName: target, MinVersion: tls.VersionTLS13,
		// As the app: the pin is the only trust.
		InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 || sha256.Sum256(cs.PeerCertificates[0].RawSubjectPublicKeyInfo) != pin {
				return errors.New("certificate does not match the pin")
			}
			return nil
		},
	}
}

// localRelay runs the real relay here, behind two delaying proxies: one for
// the phone's side, one for the host's.
func localRelay(ctx context.Context, log *slog.Logger, o options) (phone, host string, linkTLS *tls.Config, err error) {
	cert, _, err := selfSigned(localName)
	if err != nil {
		return "", "", nil, err
	}
	leaf, _ := x509.ParseCertificate(cert.Certificate[0])
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	r := &passthrough.Relay{
		Suffixes: []string{"." + localName}, LinkName: localName,
		LinkTLS:     &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13},
		DialTimeout: 10 * time.Second, MaxWaitingPerHost: 16, Log: log, EarlyHello: o.early,
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", "", nil, err
	}
	go r.Serve(ctx, lis)
	phone, err = delayProxy(ctx, lis.Addr().String(), o.phoneRTT/2)
	if err != nil {
		return "", "", nil, err
	}
	host, err = delayProxy(ctx, lis.Addr().String(), o.hostRTT/2)
	if err != nil {
		return "", "", nil, err
	}
	return phone, host, &tls.Config{ServerName: localName, RootCAs: roots, MinVersion: tls.VersionTLS13}, nil
}

// delayProxy forwards to target, holding each chunk oneWay in both directions,
// as a path that long would; the connect itself pays a full round trip.
func delayProxy(ctx context.Context, target string, oneWay time.Duration) (string, error) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	go func() { <-ctx.Done(); lis.Close() }()
	go func() {
		for {
			c, err := lis.Accept()
			if err != nil {
				return
			}
			go func() {
				time.Sleep(2 * oneWay) // SYN and SYN-ACK
				up, err := net.Dial("tcp", target)
				if err != nil {
					c.Close()
					return
				}
				var once sync.Once
				done := func() { once.Do(func() { c.Close(); up.Close() }) }
				go pump(up, c, oneWay, done)
				pump(c, up, oneWay, done)
			}()
		}
	}()
	return lis.Addr().String(), nil
}

type chunk struct {
	b  []byte
	at time.Time
}

// pump copies src to dst, each chunk delivered oneWay after it was read.
func pump(dst, src net.Conn, oneWay time.Duration, done func()) {
	q := make(chan chunk, 1024)
	go func() {
		defer done()
		for c := range q {
			time.Sleep(time.Until(c.at))
			if _, err := dst.Write(c.b); err != nil {
				return
			}
		}
	}()
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			q <- chunk{b: slices.Clone(buf[:n]), at: time.Now().Add(oneWay)}
		}
		if err != nil {
			close(q)
			return
		}
	}
}

type stampListener struct {
	net.Listener
	at chan time.Time
}

func (s *stampListener) Accept() (net.Conn, error) {
	c, err := s.Listener.Accept()
	if err == nil {
		select {
		case s.at <- time.Now():
		default:
		}
	}
	return c, err
}

func selfSigned(cn string) (tls.Certificate, [32]byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, [32]byte{}, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: cn}, DNSNames: []string{cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, [32]byte{}, err
	}
	leaf, _ := x509.ParseCertificate(der)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, sha256.Sum256(leaf.RawSubjectPublicKeyInfo), nil
}
