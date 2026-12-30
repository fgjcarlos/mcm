package diagnostics

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"

	"github.com/fgjcarlos/mcm/internal/config"
)

// VerifyActiveOptions configures an active config verification.
//
// Issue #293 (P0): the deploy service uses VerifyActive to confirm that a
// freshly-applied Mosquitto configuration is in effect on the broker
// before marking the deployment as active_verified. The verifier runs
// against the live broker with credentials and topic filters derived from
// the rendered ACL/passwd bodies — not from a cached "applied" state.
type VerifyActiveOptions struct {
	Config   config.MosquittoConfig
	Username string
	Password string
	// AllowedTopic is the concrete topic the positive stage subscribes
	// to and publishes on.
	AllowedTopic string
	// DeniedTopic is the topic the caller believes the ACL denies. It is
	// kept for API compatibility and is not consumed by the negative
	// stage, which authenticates an unknown user instead of evaluating
	// a topic permission.
	DeniedTopic      string
	DialTimeout      time.Duration
	RoundTripTimeout time.Duration
	SubTimeout       time.Duration
	TLS              *tls.Config // optional; nil = plaintext
}

// VerifyActiveResult is the outcome of a single VerifyActive call.
type VerifyActiveResult struct {
	OK              bool
	Stage           string // "connect", "positive_subscribe", "positive_roundtrip", "negative", "negative_permission"
	Message         string
	PositiveMessage string
	NegativeMessage string
	// DeniedTopicMessage reports the outcome of the negative permission
	// stage: the broker must refuse a subscription to the topic the
	// rendered policy denies for the probe identity. It reports a skipped
	// stage when the rendered policy denies nothing for that identity.
	DeniedTopicMessage string
}

// VerifierFunc is a function adapter that satisfies any interface
// expecting a single VerifyActive method (issue #293). Lets callers
// pass `diagnostics.VerifyActive` directly as a deploy.ActiveVerifier.
type VerifierFunc func(ctx context.Context, opts VerifyActiveOptions) VerifyActiveResult

// VerifyActive implements the method on VerifierFunc.
func (f VerifierFunc) VerifyActive(ctx context.Context, opts VerifyActiveOptions) VerifyActiveResult {
	return f(ctx, opts)
}

// VerifyActive verifies that the broker is serving the freshly-applied
// configuration by running three checks:
//
//  1. Positive — subscribe to a topic the new ACL grants, publish a
//     message via a second connection as the same user, and assert the
//     subscriber receives the message. This proves the broker is
//     accepting the new passwd credentials AND honouring the new ACL
//     grant.
//  2. Negative (authentication) — authenticate with a username that is
//     absent from the rendered passwd and assert the broker rejects the
//     connection. This proves the broker enforces the new authentication.
//  3. Negative (permission) — subscribe to the topic the rendered policy
//     denies for the probe identity and assert the broker refuses the
//     subscription. This proves the rendered denial is in effect too, so
//     the broker is not serving an older or wider policy.
//
// All three checks must pass for the result to be OK. The caller (deploy
// service) is expected to invoke VerifyActive with bounded retries and
// backoff and to roll back from snapshot on persistent failure.
//
// The permission stage is skipped (and reported as skipped) when the
// rendered policy denies nothing for the probe identity: there is no
// expected denial to prove, and the verifier must not invent one. The
// stage proves the denial of one concrete topic; it does not evaluate the
// whole effective permission table (every deny line, every pattern line,
// the anonymous section).
func VerifyActive(ctx context.Context, opts VerifyActiveOptions) VerifyActiveResult {
	if opts.DialTimeout == 0 {
		opts.DialTimeout = 2 * time.Second
	}
	if opts.RoundTripTimeout == 0 {
		opts.RoundTripTimeout = 2 * time.Second
	}
	if opts.SubTimeout == 0 {
		opts.SubTimeout = 2 * time.Second
	}

	broker := net.JoinHostPort(strings.TrimSpace(opts.Config.Host), strconv.Itoa(opts.Config.Port))

	// --- Positive test -------------------------------------------------
	posMsg, posOK := runPositiveTest(ctx, broker, opts)
	if !posOK {
		return VerifyActiveResult{
			OK:              false,
			Stage:           "positive",
			Message:         posMsg,
			PositiveMessage: posMsg,
		}
	}

	// --- Negative test: the new authentication is enforced ---------------
	negMsg, negOK := runNegativeTest(ctx, broker, opts)

	// --- Negative test: the new denial is enforced ----------------------
	deniedMsg, deniedOK := runDeniedTopicTest(ctx, broker, opts)

	stage := "ok"
	switch {
	case !negOK:
		stage = "negative"
	case !deniedOK:
		stage = "negative_permission"
	}

	return VerifyActiveResult{
		OK:                 negOK && deniedOK,
		Stage:              stage,
		Message:            summarizeActive(posMsg, negMsg, deniedMsg),
		PositiveMessage:    posMsg,
		NegativeMessage:    negMsg,
		DeniedTopicMessage: deniedMsg,
	}
}

// waitToken waits for an MQTT operation and returns why it failed. A token that
// is still pending has no error of its own, so a timeout gets one here.
func waitToken(token mqtt.Token, timeout time.Duration) error {
	if !token.WaitTimeout(timeout) {
		return fmt.Errorf("no answer from the broker within %s", timeout)
	}
	return token.Error()
}

// runPositiveTest connects, subscribes to AllowedTopic, and waits for a
// message published on the same topic via a second connection. Returns
// (message, true) on success.
func runPositiveTest(ctx context.Context, broker string, opts VerifyActiveOptions) (string, bool) {
	// Bidirectional channel local to this function; the paho callback
	// sends into it and we receive below.
	received := make(chan struct{}, 1)

	// Subscriber client.
	subOpts := newPahoOptions(broker, ProbeClientIDPrefix+"sub-"+randSuffix(), opts.Username, opts.Password, opts.TLS, opts.DialTimeout)
	subClient := mqtt.NewClient(subOpts)
	if err := waitToken(subClient.Connect(), opts.DialTimeout); err != nil {
		subClient.Disconnect(0)
		return fmt.Sprintf("positive: connect as %q failed: %v", opts.Username, err), false
	}
	defer subClient.Disconnect(100) //nolint:errcheck

	subToken := subClient.Subscribe(opts.AllowedTopic, 1, func(_ mqtt.Client, m mqtt.Message) {
		select {
		case received <- struct{}{}:
		default:
		}
	})
	if err := waitToken(subToken, opts.SubTimeout); err != nil {
		return fmt.Sprintf("positive: subscribe to %q failed: %v", opts.AllowedTopic, err), false
	}

	// Publisher client (separate connection).
	pubOpts := newPahoOptions(broker, ProbeClientIDPrefix+"pub-"+randSuffix(), opts.Username, opts.Password, opts.TLS, opts.DialTimeout)
	pubClient := mqtt.NewClient(pubOpts)
	if err := waitToken(pubClient.Connect(), opts.DialTimeout); err != nil {
		pubClient.Disconnect(0)
		return fmt.Sprintf("positive: publisher connect failed: %v", err), false
	}
	defer pubClient.Disconnect(100) //nolint:errcheck

	pubToken := pubClient.Publish(opts.AllowedTopic, 1, false, "mcm-verify")
	if err := waitToken(pubToken, opts.DialTimeout); err != nil {
		return fmt.Sprintf("positive: publish to %q failed: %v", opts.AllowedTopic, err), false
	}

	select {
	case <-received:
		return fmt.Sprintf("positive: round-trip on %q OK", opts.AllowedTopic), true
	case <-time.After(opts.RoundTripTimeout):
		return fmt.Sprintf("positive: subscriber did not receive publish within %s", opts.RoundTripTimeout), false
	case <-ctx.Done():
		return fmt.Sprintf("positive: cancelled: %v", ctx.Err()), false
	}
}

// runNegativeTest attempts to authenticate with a username that does
// NOT exist in the rendered passwd and asserts the broker rejects the
// connection.
//
// The check covers the authentication path. The permission path is
// covered by runDeniedTopicTest, which subscribes to the topic the
// rendered policy denies.
func runNegativeTest(ctx context.Context, broker string, opts VerifyActiveOptions) (string, bool) {
	clientOpts := newPahoOptions(broker, ProbeClientIDPrefix+"neg-"+randSuffix(), "mcm-verify-nonexistent-user", "mcm-verify-dummy-pass", opts.TLS, opts.DialTimeout)
	client := mqtt.NewClient(clientOpts)
	if err := waitToken(client.Connect(), opts.DialTimeout); err != nil {
		client.Disconnect(0)
		return fmt.Sprintf("negative: connect with unknown user correctly rejected: %v", err), true
	}
	// We connected — this is the failure case: an unknown user was
	// accepted. The broker is using the OLD config (no auth check).
	client.Disconnect(0)
	return "negative: broker accepted unknown user (expected rejection; broker may be serving the OLD passwd)", false
}

// ProbeClientIDPrefix starts the client id of every connection the
// activation probe opens. The onboarding connection test in the UI ignores
// connections whose client id carries it (they are MCM's own, not the
// operator's client); frontend/src/features/mqtt-users/ConnectionTestStep.tsx
// mirrors the value as MCM_PROBE_CLIENT_PREFIX and probe_prefix_test.go pins
// that both stay equal.
const ProbeClientIDPrefix = "mcm-verify-"

// mqttSubscriptionRefused is the SUBACK return code a broker sends when it
// refuses a subscription (MQTT 3.1.1 failure code 0x80).
const mqttSubscriptionRefused = 0x80

// deniedProbeSegment is the fixed topic level the verifier substitutes for a
// wildcard level of a denied filter, so the probe always subscribes to one
// concrete topic name.
const deniedProbeSegment = "mcm-verify"

// runDeniedTopicTest asserts that the broker refuses a subscription to the
// topic the rendered policy denies for the probe identity.
//
// This is the negative permission half of the verification (issue #293,
// S22): the positive stage proves the rendered grant is in effect, this
// stage proves the rendered denial is in effect too. A broker that grants
// the denied topic is serving a policy that is not the one MCM wrote.
//
// The stage is skipped — and reported as skipped — when the rendered policy
// denies nothing for the probe identity: there is no expected denial to
// prove and the verifier must not invent one.
func runDeniedTopicTest(ctx context.Context, broker string, opts VerifyActiveOptions) (string, bool) {
	filter := strings.TrimSpace(opts.DeniedTopic)
	if filter == "" {
		return "negative permission: skipped (the rendered policy denies nothing for this identity)", true
	}
	topic, ok := ConcreteDeniedTopic(filter)
	if !ok {
		return fmt.Sprintf("negative permission: skipped (%q is not a usable topic filter)", filter), true
	}

	clientOpts := newPahoOptions(broker, ProbeClientIDPrefix+"deny-"+randSuffix(), opts.Username, opts.Password, opts.TLS, opts.DialTimeout)
	client := mqtt.NewClient(clientOpts)
	if err := waitToken(client.Connect(), opts.DialTimeout); err != nil {
		client.Disconnect(0)
		return fmt.Sprintf("negative permission: could not authenticate as %q to evaluate the denied topic %q: %v", opts.Username, topic, err), false
	}
	defer client.Disconnect(100) //nolint:errcheck

	subToken := client.Subscribe(topic, 1, func(mqtt.Client, mqtt.Message) {})
	if err := waitToken(subToken, opts.SubTimeout); err != nil {
		return fmt.Sprintf("negative permission: could not evaluate the denied topic %q: %v", topic, err), false
	}
	granted, found := subscriptionResult(subToken, topic)
	if !found {
		return fmt.Sprintf("negative permission: the broker reported no subscription result for the denied topic %q", topic), false
	}
	if granted == mqttSubscriptionRefused {
		return fmt.Sprintf("negative permission: the broker refused the subscription to the denied topic %q (0x%02x)", topic, granted), true
	}
	return fmt.Sprintf("negative permission: the broker granted the subscription to the denied topic %q (qos %d); the rendered denial is not in effect", topic, granted), false
}

// subscriptionResult returns the SUBACK return code the broker sent for the
// given topic.
func subscriptionResult(token mqtt.Token, topic string) (byte, bool) {
	sub, ok := token.(*mqtt.SubscribeToken)
	if !ok {
		return 0, false
	}
	result := sub.Result()
	granted, ok := result[topic]
	return granted, ok
}

// ConcreteDeniedTopic turns a denied topic filter into one concrete topic
// name a verifier can subscribe to.
//
// Wildcard levels are replaced by the fixed probe segment, so the probe
// never subscribes to a filter. A filter the verifier cannot concretize
// (a wildcard that is not the last level, or a level that mixes a
// wildcard with other characters) yields no topic and the stage is
// skipped.
//
// The deploy service uses the same function to decide whether a denial is
// unambiguous, so the topic it checks and the topic the verifier probes
// are always the same one.
func ConcreteDeniedTopic(filter string) (string, bool) {
	if filter == "" {
		return "", false
	}
	levels := strings.Split(filter, "/")
	out := make([]string, 0, len(levels))
	for i, level := range levels {
		switch {
		case level == "#":
			if i != len(levels)-1 {
				return "", false
			}
			out = append(out, deniedProbeSegment)
		case level == "+":
			out = append(out, deniedProbeSegment)
		case strings.ContainsAny(level, "+#"):
			return "", false
		default:
			out = append(out, level)
		}
	}
	topic := strings.Join(out, "/")
	if topic == "" {
		return "", false
	}
	return topic, true
}

// newPahoOptions builds a paho client options struct that targets the
// given broker with the given credentials and optional TLS config. With TLS
// there is one address only: Paho tries every address in order, so a tcp://
// one would send the credentials in the clear.
func newPahoOptions(broker, clientID, username, password string, tlsCfg *tls.Config, dialTimeout time.Duration) *mqtt.ClientOptions {
	scheme := "tcp"
	if tlsCfg != nil {
		scheme = "ssl"
	}
	opts := mqtt.NewClientOptions().
		AddBroker(scheme + "://" + broker).
		SetClientID(clientID).
		SetUsername(username).
		SetPassword(password).
		SetCleanSession(true).
		SetConnectTimeout(dialTimeout).
		SetAutoReconnect(false).
		SetConnectRetry(false).
		SetConnectRetryInterval(0)
	if tlsCfg != nil {
		opts = opts.SetTLSConfig(tlsCfg)
	}
	return opts
}

var verifyRandMu sync.Mutex
var verifyRandSeq uint64

// randSuffix returns a process-unique suffix used to keep MQTT client
// IDs distinct between sub-tests and between sub/pub pairs.
func randSuffix() string {
	verifyRandMu.Lock()
	defer verifyRandMu.Unlock()
	verifyRandSeq++
	return strconv.FormatUint(verifyRandSeq, 36)
}

// summarizeActive builds the top-level Message for the verifier result.
func summarizeActive(posMsg, negMsg, deniedMsg string) string {
	return posMsg + "; " + negMsg + "; " + deniedMsg
}
