package azure

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/messaging/azservicebus"
	"github.com/Azure/go-amqp"

	"github.com/samuelstrom93/lazybus/internal/bus"
)

func TestAddConnectionStrings(t *testing.T) {
	b := New()
	defer b.Close(context.Background())

	ns, err := b.AddConnectionString("Endpoint=sb://sb-prod-weu.servicebus.windows.net/;SharedAccessKeyName=k;SharedAccessKey=dGVzdA==", 0)
	if err != nil {
		t.Fatal(err)
	}
	if ns.Name != "sb-prod-weu" || ns.FQDN != "sb-prod-weu.servicebus.windows.net" {
		t.Fatalf("SAS namespace = %+v", ns)
	}

	em, err := b.AddConnectionString(EmulatorConnectionString("localhost", 5682), 5310)
	if err != nil {
		t.Fatal(err)
	}
	if em.Name != "emulator" || em.FQDN != "localhost:5682" {
		t.Fatalf("emulator namespace = %+v", em)
	}

	// The same namespace twice is listed once.
	if _, err := b.AddConnectionString(EmulatorConnectionString("localhost", 5682), 5310); err != nil {
		t.Fatal(err)
	}
	nss, _ := b.Namespaces(context.Background())
	if len(nss) != 2 {
		t.Fatalf("namespaces = %+v", nss)
	}
	if !b.conns[1].emulator || b.conns[0].emulator {
		t.Fatal("emulator flag not set from UseDevelopmentEmulator")
	}

	if _, err := b.AddConnectionString("SharedAccessKey=x", 0); err == nil {
		t.Fatal("connection string without Endpoint accepted")
	}
	if _, err := b.AddConnectionString("Endpoint=sb://localhost:5682;SharedAccessKeyName=k;SharedAccessKey=x;UseDevelopmentEmulator=yes", 5310); err == nil {
		t.Fatal("UseDevelopmentEmulator=yes accepted (strconv.ParseBool rejects it, like the SDK)")
	}
	if !IsEmulatorConnectionString("Endpoint=sb://localhost:5682;SharedAccessKeyName=k;SharedAccessKey=x;UseDevelopmentEmulator=TRUE") {
		t.Fatal("UseDevelopmentEmulator=TRUE not recognised")
	}
}

// TestDropReceiverKeepsReplacement: a late failure of an old receiver must
// not evict the receiver another call has cached since.
func TestDropReceiverKeepsReplacement(t *testing.T) {
	b := New()
	defer b.Close(context.Background())
	if _, err := b.AddConnectionString(EmulatorConnectionString("localhost", 5682), 5310); err != nil {
		t.Fatal(err)
	}
	c := b.conns[0]
	key := receiverKey{"orders", bus.KindQueue, bus.DeadLetter}
	old, err := c.receiver(key) // receivers attach lazily: no network here
	if err != nil {
		t.Fatal(err)
	}
	c.dropReceiver(key, old)
	fresh, err := c.receiver(key)
	if err != nil || fresh == old {
		t.Fatalf("receiver not replaced after drop: %v", err)
	}
	c.dropReceiver(key, old) // stale failure arrives late
	if got, _ := c.receiver(key); got != fresh {
		t.Fatal("stale drop evicted the fresh receiver")
	}
}

// TestAddNamespaceWithCLICredential checks the --namespace wiring without
// calling az: clients are lazy, so nothing touches the network here.
func TestAddNamespaceWithCLICredential(t *testing.T) {
	cred, err := azidentity.NewAzureCLICredential(nil)
	if err != nil {
		t.Fatal(err)
	}
	b := New()
	defer b.Close(context.Background())
	ns, err := b.AddNamespace("sb-test-weu", cred)
	if err != nil {
		t.Fatal(err)
	}
	if ns.Name != "sb-test-weu" || ns.FQDN != "sb-test-weu.servicebus.windows.net" {
		t.Fatalf("namespace = %+v", ns)
	}
	if b.conns[0].emulator {
		t.Fatal("--namespace marked as emulator")
	}
}

func TestUnknownNamespace(t *testing.T) {
	_, err := New().ListEntities(context.Background(), bus.Namespace{Name: "x", FQDN: "x.servicebus.windows.net"})
	if bus.KindOf(err) != bus.ErrNotFound {
		t.Fatalf("err = %v", err)
	}
}

func TestUseEntities(t *testing.T) {
	b := New()
	defer b.Close(context.Background())
	ns, err := b.AddConnectionString(EmulatorConnectionString("localhost", 5682), 5310)
	if err != nil {
		t.Fatal(err)
	}
	want := []bus.Entity{{Path: "orders", Kind: bus.KindQueue}, {Path: "order-events/billing", Kind: bus.KindSubscription}}
	if err := b.UseEntities(ns, want); err != nil {
		t.Fatal(err)
	}
	// Nothing is listed (no network): the named entities, sorted, with
	// unknown counts on the emulator.
	got, err := b.ListEntities(context.Background(), ns)
	if err != nil || !reflect.DeepEqual(got, []bus.Entity{want[1], want[0]}) {
		t.Fatalf("entities %+v, %v", got, err)
	}
	if err := b.UseEntities(bus.Namespace{Name: "x", FQDN: "x"}, want); bus.KindOf(err) != bus.ErrNotFound {
		t.Fatalf("unknown namespace: %v", err)
	}
}

func TestManageHint(t *testing.T) {
	// A management call's error as the admin client returns it.
	httpErr := func(status int, detail string) error {
		body := fmt.Sprintf("<Error><Code>%d</Code><Detail>%s</Detail></Error>", status, detail)
		return runtime.NewResponseError(&http.Response{StatusCode: status, Status: http.StatusText(status),
			Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))})
	}
	// S4: Azure answers a Listen+Send rule (no Manage), a wrong key and an
	// unknown key name alike, and an invalid Entra token with "Generic".
	for _, detail := range []string{
		"InvalidSignature: The token has an invalid signature. TrackingId:x, SystemTracker:NoSystemTracker, Timestamp:2026-10-18T20:42:00",
		"Generic: Generic. TrackingId:x, SystemTracker:NoSystemTracker, Timestamp:2026-10-18T20:42:00",
	} {
		err := manageHint(mapErr("list entities sb-prod-weu", httpErr(401, detail)))
		if bus.KindOf(err) != bus.ErrUnauthorized || err.Error() != "list entities sb-prod-weu: HTTP 401: the credential lacks Manage rights "+
			"or is invalid; without Manage, open entities with --entity <queue|topic/subscription>" {
			t.Errorf("%s: %v", detail, err)
		}
	}
	// Not the namespace refusing: no hint.
	for _, e := range []error{errors.New("AzureCLICredential: please run az login"), &azcore.ResponseError{StatusCode: 404}} {
		if err := manageHint(mapErr("list entities", e)); strings.Contains(err.Error(), "Manage") {
			t.Errorf("%v: %v", e, err)
		}
	}
}

func TestClassify(t *testing.T) {
	cases := []struct {
		err  error
		kind bus.ErrorKind
		msg  string
	}{
		{context.DeadlineExceeded, bus.ErrTimeout, "timed out"},
		{fmt.Errorf("wrapped: %w", context.Canceled), bus.ErrCanceled, "canceled"},
		{&amqp.Error{Condition: amqp.ErrCondNotFound, Description: "The messaging entity 'x' could not be found. TrackingId:abc, SystemTracker:x, Timestamp:now"},
			bus.ErrNotFound, "amqp:not-found: The messaging entity 'x' could not be found"},
		{&amqp.Error{Condition: amqp.ErrCondNotAllowed}, bus.ErrNotAllowed, "amqp:not-allowed"},
		{&amqp.Error{Condition: "com.microsoft:server-busy", Description: "busy"}, bus.ErrThrottled, "com.microsoft:server-busy: busy"},
		{&amqp.Error{Condition: "com.microsoft:message-lock-lost", Description: "The lock supplied is invalid."}, bus.ErrLockLost, "com.microsoft:message-lock-lost: The lock supplied is invalid."},
		{&azservicebus.Error{Code: azservicebus.CodeLockLost}, bus.ErrLockLost, "(locklost): unknown error"},
		{&azcore.ResponseError{StatusCode: 401, ErrorCode: "Unauthorized"}, bus.ErrUnauthorized, "HTTP 401 Unauthorized"},
		{&azcore.ResponseError{StatusCode: 404}, bus.ErrNotFound, "HTTP 404"},
		{errors.New("AzureCLICredential: Azure CLI not found on path\nmore"), bus.ErrUnauthorized, "az CLI credential: AzureCLICredential: Azure CLI not found on path"},
		{errors.New("\n first line \nsecond"), bus.ErrUnknown, "first line"},
	}
	for _, tc := range cases {
		err := mapErr("op", tc.err)
		var be *bus.Error
		if !errors.As(err, &be) {
			t.Fatalf("%v: not a *bus.Error", tc.err)
		}
		if be.Kind != tc.kind || be.Msg != tc.msg || be.Op != "op" {
			t.Errorf("%v: got %v %q, want %v %q", tc.err, be.Kind, be.Msg, tc.kind, tc.msg)
		}
		if !errors.Is(err, tc.err) {
			t.Errorf("%v: original error not unwrapped", tc.err)
		}
	}
}

func TestLabelSessionful(t *testing.T) {
	sessionful := mapErr("peek q", &amqp.Error{Condition: amqp.ErrCondNotAllowed,
		Description: "It is not possible for an entity that requires sessions to create a non-sessionful message receiver. TrackingId:x"})
	labelSessionful(sessionful)
	if sessionful.Error() != "peek q: "+bus.SessionfulActive {
		t.Errorf("sessionful: %v", sessionful)
	}
	// Any other not-allowed keeps the broker's reason.
	other := mapErr("peek q", &amqp.Error{Condition: amqp.ErrCondNotAllowed, Description: "Cannot receive from an entity with auto-forwarding enabled."})
	labelSessionful(other)
	if other.Error() != "peek q: amqp:not-allowed: Cannot receive from an entity with auto-forwarding enabled." {
		t.Errorf("other: %v", other)
	}
}

func TestSafeRecoversPanic(t *testing.T) {
	err := Safe("list entities", func() error { panic("nil pointer") })
	if bus.KindOf(err) != bus.ErrUnknown || err.Error() != "list entities: SDK panic: nil pointer" {
		t.Fatalf("err = %v", err)
	}
}

func TestToMessage(t *testing.T) {
	seq, at := int64(7), time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC)
	reason := "SchemaMismatch"
	uuid := amqp.UUID{0x6f, 0x1c, 0x2b, 0x9e, 0x4d, 0x2a, 0x4c, 0x1e, 0x9b, 0x7a, 0, 0, 0, 0, 0, 1}
	m := toMessage(&azservicebus.ReceivedMessage{
		SequenceNumber:   &seq,
		EnqueuedTime:     &at,
		DeadLetterReason: &reason,
		ApplicationProperties: map[string]any{
			"s": "x", "i": int32(1), "l": int64(2), "d": 0.5, "b": true, "g": uuid, "t": at,
			bus.MarkerDeadLetterReason: reason, bus.MarkerDeadLetterErrorDescription: "desc",
		},
	})
	if m.SequenceNumber != 7 || !m.EnqueuedTime.Equal(at) || m.DeadLetterReason != reason {
		t.Fatalf("message = %+v", m)
	}
	want := []struct {
		key string
		typ bus.PropertyType
		val any
	}{
		{"b", bus.TypeBool, true}, {"d", bus.TypeDouble, 0.5}, {"g", bus.TypeGUID, "6f1c2b9e-4d2a-4c1e-9b7a-000000000001"},
		{"i", bus.TypeInt, int32(1)}, {"l", bus.TypeLong, int64(2)}, {"s", bus.TypeString, "x"}, {"t", bus.TypeDateTime, at},
	}
	if len(m.Properties) != len(want) {
		t.Fatalf("properties = %+v (markers must be removed)", m.Properties)
	}
	for i, w := range want {
		p := m.Properties[i]
		if p.Key != w.key || p.Type != w.typ || p.Value != w.val {
			t.Errorf("property %d = %+v, want %+v", i, p, w)
		}
	}
}

func TestUnsupportedBody(t *testing.T) {
	seq := int64(7)
	// A value-body message as the SDK receives it: Body is nil, the value
	// is only in the raw message, and a copy would send an empty body.
	m := toMessage(&azservicebus.ReceivedMessage{
		SequenceNumber: &seq,
		RawAMQPMessage: &azservicebus.AMQPAnnotatedMessage{
			Body:       azservicebus.AMQPAnnotatedMessageBody{Value: "hello"},
			Properties: &azservicebus.AMQPAnnotatedMessageProperties{MessageID: "m-7"},
		},
	})
	if m.Unsupported != "AMQP value body" {
		t.Fatalf("value body: Unsupported = %q", m.Unsupported)
	}
	raw := func(body azservicebus.AMQPAnnotatedMessageBody, id any) *azservicebus.AMQPAnnotatedMessage {
		return &azservicebus.AMQPAnnotatedMessage{Body: body, Properties: &azservicebus.AMQPAnnotatedMessageProperties{MessageID: id}}
	}
	one := azservicebus.AMQPAnnotatedMessageBody{Data: [][]byte{[]byte("x")}}
	for _, tc := range []struct {
		raw  *azservicebus.AMQPAnnotatedMessage
		want string
	}{
		{raw(one, "m-1"), ""},
		{raw(one, nil), ""},
		{nil, ""},
		{raw(azservicebus.AMQPAnnotatedMessageBody{Sequence: [][]any{{1, 2}}}, "m-1"), "AMQP sequence body"},
		{raw(azservicebus.AMQPAnnotatedMessageBody{Data: [][]byte{[]byte("a"), []byte("b")}}, "m-1"), "2 data sections"},
		{raw(azservicebus.AMQPAnnotatedMessageBody{}, "m-1"), "0 data sections"},
		{raw(one, uint64(42)), "message-id is ulong"},
		{raw(one, []byte{1}), "message-id is binary"},
		{raw(azservicebus.AMQPAnnotatedMessageBody{Value: 1}, amqp.UUID{}), "AMQP value body, message-id is uuid"},
		// The SDK drops a non-string correlation-id on receive.
		{&azservicebus.AMQPAnnotatedMessage{Body: one, Properties: &azservicebus.AMQPAnnotatedMessageProperties{
			MessageID: "m-1", CorrelationID: amqp.UUID{}}}, "correlation-id is uuid"},
		{&azservicebus.AMQPAnnotatedMessage{Body: one, Properties: &azservicebus.AMQPAnnotatedMessageProperties{
			MessageID: "m-1", CorrelationID: "corr"}}, ""},
	} {
		if got := unsupported(tc.raw); got != tc.want {
			t.Errorf("unsupported(%+v) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestOutgoingCopy(t *testing.T) {
	seq, at, ttl := int64(7), time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC), 30*time.Minute
	str := func(s string) *string { return &s }
	uuid := amqp.UUID{0x6f, 0x1c, 0x2b, 0x9e, 0x4d, 0x2a, 0x4c, 0x1e, 0x9b, 0x7a, 0, 0, 0, 0, 0, 1}
	in := &azservicebus.ReceivedMessage{
		MessageID: "orig", SequenceNumber: &seq, EnqueuedTime: &at, LockedUntil: &at, DeliveryCount: 3,
		Body: []byte(`{"a":1}`), ContentType: str("application/json"), CorrelationID: str("corr"),
		Subject: str("OrderPlaced"), SessionID: str("s1"), PartitionKey: str("s1"), To: str("to"),
		ReplyTo: str("rt"), ReplyToSessionID: str("rts"), TimeToLive: &ttl,
		DeadLetterReason: str("r"), DeadLetterErrorDescription: str("d"), DeadLetterSource: str("src"),
		ApplicationProperties: map[string]any{
			"s": "x", "i": int32(1), "l": int64(2), "d": 0.5, "b": true, "g": uuid, "t": at,
			bus.MarkerDeadLetterReason: "r", bus.MarkerDeadLetterErrorDescription: "d",
		},
	}
	out, err := outgoing(in, "new-id", bus.Edits{})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"s": "x", "i": int32(1), "l": int64(2), "d": 0.5, "b": true, "g": uuid, "t": at}
	if !reflect.DeepEqual(out.ApplicationProperties, want) {
		t.Fatalf("properties = %#v (markers stripped, types kept)", out.ApplicationProperties)
	}
	if *out.MessageID != "new-id" || string(out.Body) != `{"a":1}` || *out.ContentType != "application/json" ||
		*out.CorrelationID != "corr" || *out.Subject != "OrderPlaced" || *out.SessionID != "s1" ||
		*out.PartitionKey != "s1" || *out.To != "to" || *out.ReplyTo != "rt" || *out.ReplyToSessionID != "rts" ||
		*out.TimeToLive != ttl || out.ScheduledEnqueueTime != nil {
		t.Fatalf("outgoing = %+v", out)
	}
	if out.TimeToLive == in.TimeToLive {
		t.Fatal("TimeToLive pointer shared with the received message")
	}
	if out, _ := outgoing(&azservicebus.ReceivedMessage{ApplicationProperties: map[string]any{bus.MarkerDeadLetterReason: "r"}}, "x", bus.Edits{}); out.ApplicationProperties != nil {
		t.Fatalf("only markers → %v, want no properties", out.ApplicationProperties)
	}

	// Pending Edits: typed values in the Go types the SDK encodes as the
	// matching AMQP types; a Guid (a string in bus) becomes amqp.UUID.
	subject, empty := "OrderFixed", ""
	edits := bus.Edits{
		Properties: []bus.PropertyEdit{
			{Key: "i", Type: bus.TypeLong, Value: int64(9)},
			{Key: "s", Remove: true},
			{Key: "g2", Type: bus.TypeGUID, Value: "6f1c2b9e-4d2a-4c1e-9b7a-000000000002"},
			{Key: "t2", Type: bus.TypeDateTime, Value: at},
		},
		Subject: &subject, ContentType: &empty,
		Body: []byte(`{"a":2}`), BodyEdited: true,
	}
	out, err = outgoing(in, "new-id", edits)
	if err != nil {
		t.Fatal(err)
	}
	g2 := amqp.UUID{0x6f, 0x1c, 0x2b, 0x9e, 0x4d, 0x2a, 0x4c, 0x1e, 0x9b, 0x7a, 0, 0, 0, 0, 0, 2}
	want = map[string]any{"i": int64(9), "l": int64(2), "d": 0.5, "b": true, "g": uuid, "t": at, "g2": g2, "t2": at}
	if !reflect.DeepEqual(out.ApplicationProperties, want) {
		t.Fatalf("edited properties = %#v", out.ApplicationProperties)
	}
	if string(out.Body) != `{"a":2}` || *out.Subject != "OrderFixed" || out.ContentType != nil || *out.CorrelationID != "corr" {
		t.Fatalf("edited outgoing = %+v", out)
	}
	if string(in.Body) != `{"a":1}` || len(in.ApplicationProperties) != 9 {
		t.Fatal("outgoing changed the received message")
	}
}

// The SDK can lose the first reply, recover its link and return a rejection
// from the new link. The adapter sees the same error if only one attempt ran.
type stubSender struct {
	calls int
	err   error
}

func (s *stubSender) SendMessage(context.Context, *azservicebus.Message, *azservicebus.SendMessageOptions) error {
	s.calls++
	return s.err
}

func (*stubSender) Close(context.Context) error { return nil }

func TestSDKSendErrorLeavesAcceptanceUnknown(t *testing.T) {
	for _, finalErr := range []error{
		&azservicebus.Error{Code: azservicebus.CodeUnauthorizedAccess},
		&amqp.Error{Condition: amqp.ErrCondNotFound},
		azservicebus.ErrMessageTooLarge,
		context.DeadlineExceeded,
	} {
		sender := &stubSender{err: finalErr}
		c := &conn{senders: map[string]messageSender{"orders": sender}}
		d := driver{&Backend{conns: []*conn{c}}}
		original := &received{&azservicebus.ReceivedMessage{}}
		definite, err := d.Send(t.Context(), c.ns, bus.Target{Name: "orders"}, original, "id", bus.Edits{})
		if c.senders["orders"] != nil {
			t.Fatal("failed send link still cached for the next operator retry")
		}
		if definite || !errors.Is(err, finalErr) || sender.calls != 1 {
			t.Errorf("final error %v: definite %v, err %v, SDK calls %d", finalErr, definite, err, sender.calls)
		}
	}
}

func TestSendCanceledBeforeSDKCall(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	sender := &stubSender{}
	c := &conn{senders: map[string]messageSender{"orders": sender}}
	d := driver{&Backend{conns: []*conn{c}}}
	definite, err := d.Send(ctx, c.ns, bus.Target{Name: "orders"}, &received{&azservicebus.ReceivedMessage{}}, "id", bus.Edits{})
	if !definite || !errors.Is(err, context.Canceled) || sender.calls != 0 {
		t.Fatalf("definite %v, err %v, SDK calls %d", definite, err, sender.calls)
	}
}

// Disable configurable retries on the dedicated send client.
func TestSendRetryOptions(t *testing.T) {
	if r := sendClientOptions().RetryOptions.MaxRetries; r >= 0 {
		t.Fatalf("send client MaxRetries = %d, want < 0 (no configurable retries)", r)
	}
}

func TestSendClientNoRetries(t *testing.T) {
	b := New()
	defer b.Close(context.Background())
	if _, err := b.AddConnectionString(EmulatorConnectionString("localhost", 5682), 5310); err != nil {
		t.Fatal(err)
	}
	cred, err := azidentity.NewAzureCLICredential(nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.AddNamespace("sb-prod-weu", cred); err != nil {
		t.Fatal(err)
	}
	for _, c := range b.conns {
		if c.sendClient == nil || c.sendClient == c.client {
			t.Errorf("%s: senders share the retrying client", c.ns.Name)
		}
	}
}
