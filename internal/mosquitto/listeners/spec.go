package listeners

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// Protocol identifies the transport protocol served by a listener.
type Protocol string

const (
	// ProtocolMQTT is the native MQTT transport protocol.
	ProtocolMQTT Protocol = "mqtt"
	// ProtocolWebSocket is the MQTT-over-WebSocket transport protocol.
	ProtocolWebSocket Protocol = "websockets"
)

// IsValid reports whether p is a supported listener protocol.
func (p Protocol) IsValid() bool {
	return p == ProtocolMQTT || p == ProtocolWebSocket
}

// ListenerSpec describes one Mosquitto listener block.
type ListenerSpec struct {
	ID        string
	Port      int
	Bind      string
	Protocols []Protocol
	Options   map[string]string
	// TLSProfile names the certificate profile that secures the listener.
	//
	// It is not rendered: the broker-side paths of the profile are injected
	// into Options before rendering, so a rotation never changes the
	// rendered configuration.
	TLSProfile    string `json:"tls_profile"`
	RestartNeeded bool
}

// Normalize applies listener defaults and canonicalizes protocol values.
func Normalize(spec *ListenerSpec) error {
	if spec == nil {
		return ErrInvalidSpec
	}
	if spec.Bind == "" {
		spec.Bind = "0.0.0.0"
	}
	for i, protocol := range spec.Protocols {
		spec.Protocols[i] = Protocol(strings.ToLower(string(protocol)))
		if !spec.Protocols[i].IsValid() {
			return ErrInvalidSpec
		}
	}
	return nil
}

// Render returns the Mosquitto configuration block for spec.
func Render(spec ListenerSpec) (string, error) {
	if err := Normalize(&spec); err != nil {
		return "", err
	}
	issues, _ := Validate([]ListenerSpec{spec})
	if len(issues) != 0 {
		return "", ErrInvalidSpec
	}

	protocols := append([]Protocol(nil), spec.Protocols...)
	sort.SliceStable(protocols, func(i, j int) bool { return protocols[i] < protocols[j] })

	var builder strings.Builder
	fmt.Fprintf(&builder, "listener %d %s\n", spec.Port, spec.Bind)
	for _, protocol := range protocols {
		fmt.Fprintf(&builder, "    protocol %s\n", protocol)
	}
	keys := sortedOptionKeys(spec.Options)
	for _, key := range keys {
		fmt.Fprintf(&builder, "    %s %s\n", key, renderOptionValue(spec.Options[key]))
	}
	return builder.String(), nil
}

// RenderAll renders specs ordered by bind address and port.
func RenderAll(specs []ListenerSpec) (string, error) {
	if len(specs) == 0 {
		return "# no listeners configured\n", nil
	}

	ordered := append([]ListenerSpec(nil), specs...)
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].Bind == ordered[j].Bind {
			return ordered[i].Port < ordered[j].Port
		}
		return ordered[i].Bind < ordered[j].Bind
	})

	blocks := make([]string, 0, len(ordered))
	for _, spec := range ordered {
		block, err := Render(spec)
		if err != nil {
			return "", err
		}
		blocks = append(blocks, strings.TrimSuffix(block, "\n"))
	}
	return strings.Join(blocks, "\n\n") + "\n", nil
}

func renderOptionValue(value string) string {
	if strings.ContainsAny(value, " \t\n\r\"") {
		return strconv.Quote(value)
	}
	return value
}

func sortedOptionKeys(options map[string]string) []string {
	keys := make([]string, 0, len(options))
	for key := range options {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
