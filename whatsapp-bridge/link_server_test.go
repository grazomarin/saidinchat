package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"go.mau.fi/libsignal/ecc"
	"go.mau.fi/whatsmeow"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/proto/waCert"
	"go.mau.fi/whatsmeow/proto/waWa6"
	"go.mau.fi/whatsmeow/socket"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/util/keys"
	waLog "go.mau.fi/whatsmeow/util/log"
	"golang.org/x/crypto/curve25519"
	"google.golang.org/protobuf/proto"
)

// whatsAppServer speaks as much of WhatsApp's protocol as linking needs, so that whatsmeow's
// own pairing, reconnecting and logout run against the bridge. It is on this computer, and
// the clients that use it can reach nothing else.
type whatsAppServer struct {
	*testing.T
	address string
	static  *keys.KeyPair
	cert    []byte
	refuses bool // to log a device out

	mu      sync.Mutex
	current *serverConn
	logins  []uint64 // the accounts that connected with a login
	asked   []string // for what
}

type serverConn struct {
	*whatsAppServer
	ctx         context.Context
	socket      *websocket.Conn
	incoming    []byte
	read, write cipher.AEAD
	reads       uint32
	writing     sync.Mutex
	writes      uint32
	identity    []byte // of a device that wants to link
}

func startWhatsApp(t *testing.T) *whatsAppServer {
	s := &whatsAppServer{T: t, static: keys.NewKeyPair()}
	root, middle := keys.NewKeyPair(), keys.NewKeyPair()
	usual := whatsmeow.WACertPubKey
	whatsmeow.WACertPubKey = *root.Pub
	t.Cleanup(func() { whatsmeow.WACertPubKey = usual })
	certify := func(by *keys.KeyPair, issuer, serial uint32, key *keys.KeyPair) (details, signature []byte) {
		details, _ = proto.Marshal(&waCert.CertChain_NoiseCertificate_Details{IssuerSerial: &issuer, Serial: &serial, Key: key.Pub[:],
			NotBefore: proto.Uint64(uint64(time.Now().Add(-time.Hour).Unix())), NotAfter: proto.Uint64(uint64(time.Now().Add(time.Hour).Unix()))})
		signed := ecc.CalculateSignature(ecc.NewDjbECPrivateKey(*by.Priv), details)
		return details, signed[:]
	}
	chain := &waCert.CertChain{Intermediate: &waCert.CertChain_NoiseCertificate{}, Leaf: &waCert.CertChain_NoiseCertificate{}}
	chain.Intermediate.Details, chain.Intermediate.Signature = certify(root, 0, 1, middle)
	chain.Leaf.Details, chain.Leaf.Signature = certify(middle, 1, 2, s.static)
	s.cert, _ = proto.Marshal(chain)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		c := &serverConn{whatsAppServer: s, ctx: r.Context(), socket: conn}
		if err := c.serve(); err != nil && !errors.Is(err, io.EOF) && websocket.CloseStatus(err) == -1 && !errors.Is(err, net.ErrClosed) && !errors.Is(err, context.Canceled) {
			t.Logf("the server hangs up: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	s.address = server.Listener.Addr().String()
	return s
}

// use has a client take this server for WhatsApp.
func (s *whatsAppServer) use(client *whatsmeow.Client) {
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "tcp", s.address)
	}
	http := &http.Client{Transport: &http.Transport{DialContext: dial, DialTLSContext: dial, DisableKeepAlives: true}}
	client.SetPreLoginHTTPClient(http)
	client.SetWebsocketHTTPClient(http)
	client.SetMediaHTTPClient(http)
}

func (c *serverConn) readFrame() ([]byte, error) {
	for {
		if len(c.incoming) >= 3 {
			length := int(c.incoming[0])<<16 | int(c.incoming[1])<<8 | int(c.incoming[2])
			if len(c.incoming) >= 3+length {
				frame := c.incoming[3 : 3+length]
				c.incoming = c.incoming[3+length:]
				return frame, nil
			}
		}
		_, data, err := c.socket.Read(c.ctx)
		if err != nil {
			return nil, err
		}
		c.incoming = append(c.incoming, data...)
	}
}

func (c *serverConn) writeFrame(data []byte) error {
	return c.socket.Write(c.ctx, websocket.MessageBinary, append([]byte{byte(len(data) >> 16), byte(len(data) >> 8), byte(len(data))}, data...))
}

// noise is the server's side of the handshake.
type noise struct {
	hash, salt []byte
	key        cipher.AEAD
	count      uint32
}

func gcm(key []byte) cipher.AEAD {
	block, _ := aes.NewCipher(key)
	sealed, _ := cipher.NewGCM(block)
	return sealed
}

func nonce(count uint32) []byte { return binary.BigEndian.AppendUint32(make([]byte, 8), count) }

func (n *noise) add(data []byte) {
	sum := sha256.Sum256(append(slices.Clone(n.hash), data...))
	n.hash = sum[:]
}

func (n *noise) split(secret []byte) (first, second []byte) {
	both, _ := hkdf.Key(sha256.New, secret, n.salt, "", 64)
	return both[:32], both[32:]
}

func (n *noise) mix(private, public []byte) {
	secret, _ := curve25519.X25519(private, public)
	salt, key := n.split(secret)
	n.salt, n.key, n.count = salt, gcm(key), 0
}

func (n *noise) seal(data []byte) []byte {
	sealed := n.key.Seal(nil, nonce(n.count), data, n.hash)
	n.count++
	n.add(sealed)
	return sealed
}

func (n *noise) open(sealed []byte) ([]byte, error) {
	data, err := n.key.Open(nil, nonce(n.count), sealed, n.hash)
	n.count++
	n.add(sealed)
	return data, err
}

func (c *serverConn) shakeHands() (*waWa6.ClientPayload, error) {
	_, header, err := c.socket.Read(c.ctx)
	if err != nil {
		return nil, err
	}
	c.incoming = header[len(socket.WAConnHeader):]
	frame, err := c.readFrame()
	if err != nil {
		return nil, err
	}
	var hello, finish waWa6.HandshakeMessage
	if err := proto.Unmarshal(frame, &hello); err != nil {
		return nil, err
	}
	theirs, ours := hello.GetClientHello().GetEphemeral(), keys.NewKeyPair()
	n := &noise{hash: []byte(socket.NoiseStartPattern), salt: []byte(socket.NoiseStartPattern)}
	n.add(socket.WAConnHeader)
	n.add(theirs)
	n.add(ours.Pub[:])
	n.mix(ours.Priv[:], theirs)
	static := n.seal(c.static.Pub[:])
	n.mix(c.static.Priv[:], theirs)
	answer, err := proto.Marshal(&waWa6.HandshakeMessage{ServerHello: &waWa6.HandshakeMessage_ServerHello{Ephemeral: ours.Pub[:], Static: static, Payload: n.seal(c.cert)}})
	if err != nil {
		return nil, err
	}
	if err := c.writeFrame(answer); err != nil {
		return nil, err
	}
	if frame, err = c.readFrame(); err != nil {
		return nil, err
	}
	if err := proto.Unmarshal(frame, &finish); err != nil {
		return nil, err
	}
	noiseKey, err := n.open(finish.GetClientFinish().GetStatic())
	if err != nil {
		return nil, err
	}
	n.mix(ours.Priv[:], noiseKey)
	packed, err := n.open(finish.GetClientFinish().GetPayload())
	if err != nil {
		return nil, err
	}
	read, write := n.split(nil)
	c.read, c.write = gcm(read), gcm(write)
	payload := &waWa6.ClientPayload{}
	return payload, proto.Unmarshal(packed, payload)
}

func (c *serverConn) send(node waBinary.Node) {
	data, err := waBinary.Marshal(node)
	if err != nil {
		c.Errorf("%v", err)
		return
	}
	c.writing.Lock()
	defer c.writing.Unlock()
	sealed := c.write.Seal(nil, nonce(c.writes), data, nil)
	c.writes++
	c.writeFrame(sealed)
}

func (c *serverConn) receive() (*waBinary.Node, error) {
	frame, err := c.readFrame()
	if err != nil {
		return nil, err
	}
	data, err := c.read.Open(nil, nonce(c.reads), frame, nil)
	if err != nil {
		return nil, err
	}
	c.reads++
	if data, err = waBinary.Unpack(data); err != nil {
		return nil, err
	}
	return waBinary.Unmarshal(data)
}

func (c *serverConn) serve() error {
	payload, err := c.shakeHands()
	if err != nil {
		return err
	}
	c.identity = payload.GetDevicePairingData().GetEIdent()
	c.mu.Lock()
	c.whatsAppServer.current = c
	if payload.Username != nil {
		c.logins = append(c.logins, payload.GetUsername())
	}
	c.mu.Unlock()
	if payload.Username == nil {
		refs := make([]waBinary.Node, 6)
		for i := range refs {
			refs[i] = waBinary.Node{Tag: "ref", Content: fmt.Appendf(nil, "2@synthetic-%d", i)}
		}
		c.send(waBinary.Node{Tag: "iq", Attrs: waBinary.Attrs{"from": types.ServerJID, "id": "codes", "type": "set"},
			Content: []waBinary.Node{{Tag: "pair-device", Content: refs}}})
	} else {
		c.send(waBinary.Node{Tag: "success", Attrs: waBinary.Attrs{"t": time.Now().Unix()}})
	}
	for {
		node, err := c.receive()
		if err != nil {
			return err
		}
		if node.Tag != "iq" {
			continue
		}
		c.answer(node)
	}
}

func (c *serverConn) answer(node *waBinary.Node) {
	children := node.GetChildren()
	what := ""
	if len(children) > 0 {
		what = children[0].Tag
	}
	c.mu.Lock()
	c.asked = append(c.asked, what)
	c.mu.Unlock()
	result := waBinary.Node{Tag: "iq", Attrs: waBinary.Attrs{"from": types.ServerJID, "id": node.Attrs["id"], "type": "result"}}
	switch {
	case what == "pair-device-sign": // the device knows its account now, and has to come back with it
		c.send(waBinary.Node{Tag: "stream:error", Attrs: waBinary.Attrs{"code": "515"}})
		return
	case what == "remove-companion-device" && c.refuses:
		// Hanging up here would do, too, but the library then has a data race with itself.
		result.Attrs["type"] = "error"
		result.Content = []waBinary.Node{{Tag: "error", Attrs: waBinary.Attrs{"code": "500", "text": "internal-server-error"}}}
	case what == "link_code_companion_reg":
		if display := children[0].GetChildByTag("companion_platform_display").Content; !strings.HasPrefix(string(display.([]byte)), "Chrome (") {
			c.Errorf("the device calls itself %s", display)
		}
		result.Content = []waBinary.Node{{Tag: what, Content: []waBinary.Node{{Tag: "link_code_pairing_ref", Content: []byte("ref")}}}}
	case what == "count":
		result.Content = []waBinary.Node{{Tag: "count", Attrs: waBinary.Attrs{"value": 100}}}
	case node.Attrs["type"] == "result" || node.Attrs["type"] == "error":
		return
	}
	c.send(result)
}

func (s *whatsAppServer) wasAsked(what string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Contains(s.asked, what)
}

// scan does what a phone does after it has read the QR code of the client.
func (s *whatsAppServer) scan(client *whatsmeow.Client, id types.JID) {
	s.Helper()
	s.mu.Lock()
	c := s.current
	s.mu.Unlock()
	account := keys.NewKeyPair()
	details, _ := proto.Marshal(&waAdv.ADVDeviceIdentity{RawID: proto.Uint32(1), Timestamp: proto.Uint64(uint64(time.Now().Unix())), KeyIndex: proto.Uint32(1)})
	signature := ecc.CalculateSignature(ecc.NewDjbECPrivateKey(*account.Priv), bytes.Join([][]byte{{6, 0}, details, c.identity}, nil))
	signed, _ := proto.Marshal(&waAdv.ADVSignedDeviceIdentity{Details: details, AccountSignatureKey: account.Pub[:], AccountSignature: signature[:]})
	mac := hmac.New(sha256.New, client.Store.AdvSecretKey) // which is in the QR code
	mac.Write(signed)
	identity, _ := proto.Marshal(&waAdv.ADVSignedDeviceIdentityHMAC{Details: signed, HMAC: mac.Sum(nil)})
	c.send(waBinary.Node{Tag: "iq", Attrs: waBinary.Attrs{"from": types.ServerJID, "id": "agreed", "type": "set", "t": time.Now().Unix()},
		Content: []waBinary.Node{{Tag: "pair-success", Content: []waBinary.Node{
			{Tag: "device-identity", Content: identity},
			{Tag: "device", Attrs: waBinary.Attrs{"jid": id, "lid": types.JID{User: "1" + id.User, Device: id.Device, Server: types.HiddenUserServer}}},
			{Tag: "platform", Attrs: waBinary.Attrs{"name": "android"}},
		}}}})
}

// The library itself pairs, connects again and logs out here.
func TestLinkingWithTheRealProtocol(t *testing.T) {
	for _, refuses := range []bool{false, true} {
		t.Run(fmt.Sprint("the logout is refused ", refuses), func(t *testing.T) {
			t.Chdir(t.TempDir())
			server := startWhatsApp(t)
			server.refuses = refuses
			store, err := NewMessageStore()
			if err != nil {
				t.Fatal(err)
			}
			session, err := openSession(waLog.Noop)
			if err != nil {
				t.Fatal(err)
			}
			stop := make(chan os.Signal, 1)
			l, err := newLinker(waLog.Noop, testToken, &currentAPI{}, stop, make(chan ending, 4), store, session)
			if err != nil {
				t.Fatal(err)
			}
			clients := make(chan *whatsmeow.Client, 10)
			l.connect = func(ctx context.Context, client *whatsmeow.Client) error {
				server.use(client)
				err := client.ConnectContext(ctx)
				clients <- client
				return err
			}
			ended := make(chan int, 1)
			captured := captureStdout(t, func() {
				terminal.start(true)
				defer func() { terminal = console{} }()
				go func() { ended <- l.run(true) }()
				reach := func(step string) linkState {
					t.Helper()
					// The library writes fifty keys to the disk, one by one, before it says that it
					// is connected. A busy disk takes many seconds for that.
					for start := time.Now(); l.board.now().Step != step; time.Sleep(5 * time.Millisecond) {
						if time.Since(start) > time.Minute {
							t.Fatalf("waited in vain for %s: %+v, the problem: %+v", step, l.board.now(), l.board.now().Problem)
						}
					}
					return l.board.now()
				}
				order := func(do, number string) {
					t.Helper()
					if err := l.do(context.Background(), linkOrder{do: do, number: number}); err != nil {
						t.Fatalf("%s: %v", do, err)
					}
				}

				reach(stepScan)
				<-clients
				order("phone", "+1 555 010 1111")
				waitUntil(t, "the code for the phone", func() bool { return len(l.board.now().Code) == 9 })
				if code := l.board.now().Code; code[4] != '-' {
					t.Errorf("the code is %q", code)
				}
				server.scan(<-clients, otherPhone)
				reach(stepChoose)
				if _, status := getStatus(l.api); !strings.Contains(status, `"connected":true,"logged_in":true`) {
					t.Errorf("the API says %s", status)
				}
				wantOwner(t, l.store, otherPhone.User)
				if left := logins(t, l.session); len(left) != 1 || left[0] != otherPhone.String() {
					t.Errorf("logins: %v", left)
				}
				server.mu.Lock()
				if !slices.Equal(server.logins, []uint64{otherPhone.UserInt()}) {
					t.Errorf("the device came back as %v", server.logins)
				}
				server.mu.Unlock()

				order("unlink", "")
				state := reach(stepScan)
				if !server.wasAsked("remove-companion-device") || state.Problem == nil || strings.Contains(state.Problem.Text, "Linked devices") != refuses {
					t.Errorf("the phone still lists this computer, or a warning too many: %+v", state.Problem)
				}
				if left := logins(t, l.session); len(left) != 0 {
					t.Errorf("logins: %v", left)
				}
				if moved, _ := filepath.Glob("store-other-account-*/whatsapp.db"); len(moved) != 1 {
					t.Errorf("moved: %v", moved)
				}

				server.scan(<-clients, myPhone)
				reach(stepChoose)
				if err := l.do(context.Background(), linkOrder{do: "share", all: true}); err != nil {
					t.Fatal(err)
				}
				reach(stepLinked)
				if err := l.store.StoreChat(sentChat.String(), "x", sentAt); err != nil {
					t.Fatal(err)
				}
				if err := l.store.StoreMessage("M", sentChat.String(), "x", "x", sentAt, false, "", "", "", "", nil, nil, nil, 0); err != nil {
					t.Fatal(err)
				}
			})
			stop <- os.Interrupt
			if code := <-ended; code != 0 {
				t.Errorf("exit code %d", code)
			}
			for _, private := range []string{myPhone.User, otherPhone.User, "synthetic"} {
				if strings.Contains(captured, private) {
					t.Errorf("said %s in %q", private, captured)
				}
			}

			// The next start, after WhatsApp has logged the device out. A store with messages
			// takes no other account, and nothing of that account is saved.
			store, session = reopen(t)
			if err := forgetSession(session, myPhone); err != nil {
				t.Fatal(err)
			}
			if l, err = newLinker(waLog.Noop, testToken, &currentAPI{}, stop, make(chan ending, 4), store, session); err != nil {
				t.Fatal(err)
			}
			l.connect = func(ctx context.Context, client *whatsmeow.Client) error {
				server.use(client)
				defer func() { clients <- client }()
				return client.ConnectContext(ctx)
			}
			captureStdout(t, func() {
				go func() { ended <- l.run(true) }()
				waitUntil(t, "a code", func() bool { return l.board.now().Step == stepScan })
				server.scan(<-clients, otherPhone)
				waitUntil(t, "the refusal", func() bool { return l.board.now().Step == stepOther })
				if left := logins(t, l.session); len(left) != 0 {
					t.Errorf("logins: %v", left)
				}
				stop <- os.Interrupt
				<-ended
			})
		})
	}
}

func reopen(t *testing.T) (*MessageStore, *sqlstore.Container) {
	t.Helper()
	store, err := NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	session, err := openSession(waLog.Noop)
	if err != nil {
		t.Fatal(err)
	}
	return store, session
}

func getStatus(api http.Handler) (int, string) {
	request := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8090/api/status", nil)
	request.Header.Set("Authorization", "Bearer "+testToken)
	answer := httptest.NewRecorder()
	api.ServeHTTP(answer, request)
	return answer.Code, answer.Body.String()
}
