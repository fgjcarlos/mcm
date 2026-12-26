package writer

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"

	"github.com/fgjcarlos/mcm/internal/mosquitto/conf"
	"github.com/fgjcarlos/mcm/internal/mosquitto/listeners"
)

// listenerOnlyOptions are the directives Mosquitto applies to the listener
// declared before them, whether or not the line is indented.
var listenerOnlyOptions = map[string]struct{}{
	"bind_interface": {}, "cafile": {}, "capath": {}, "certfile": {}, "ciphers": {},
	"ciphers_tls1.3": {}, "crlfile": {}, "dhparamfile": {}, "http_dir": {}, "keyfile": {},
	"max_connections": {}, "max_qos": {}, "max_topic_alias": {}, "mount_point": {},
	"protocol": {}, "psk_hint": {}, "require_certificate": {}, "socket_domain": {},
	"tls_engine": {}, "tls_engine_kpass_sha1": {}, "tls_keyform": {}, "tls_version": {},
	"use_identity_as_username": {}, "use_subject_as_username": {}, "use_username_as_clientid": {},
}

// listenerScope tells which directives belong to the last listener declared.
type listenerScope struct {
	// declared is set once a listener was seen.
	declared bool
	// attached is set while the lines after it are indented under it.
	attached bool
}

func (s *listenerScope) open() { s.declared, s.attached = true, true }

// owns reports whether the next directive belongs to the listener: the
// operator indented it under the listener, or Mosquitto accepts it for a
// listener only.
func (s *listenerScope) owns(item conf.Item) bool {
	if _, only := listenerOnlyOptions[item.Key]; only {
		return s.declared
	}
	if item.Indent == 0 {
		s.attached = false
	}
	return s.attached
}

// Read returns the listeners mosquitto.conf declares, numbered in file
// order. The second result describes the ones a ListenerSpec cannot express
// (a Unix socket, a host name, a repeated option): Write removes those too,
// so the caller has to warn about them.
func (w *FileWriter) Read() ([]listeners.ListenerSpec, []string, error) {
	reader := w.Reader
	if reader == nil {
		reader = os.ReadFile
	}
	body, err := reader(w.configPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("read config %q: %w", w.configPath, err)
	}
	parsed, err := conf.ParseString(string(body), w.configPath)
	if err != nil {
		return nil, nil, fmt.Errorf("parse config %q: %w", w.configPath, err)
	}

	var (
		specs   []listeners.ListenerSpec
		skipped []string
		current *listeners.ListenerSpec
		header  string
		problem string
		scope   listenerScope
	)
	finish := func() {
		if current == nil {
			return
		}
		if problem != "" {
			skipped = append(skipped, fmt.Sprintf("%q (%s)", header, problem))
		} else {
			if len(current.Protocols) == 0 {
				current.Protocols = []listeners.Protocol{listeners.ProtocolMQTT}
			}
			current.ID = fmt.Sprintf("listener-%d", len(specs)+1)
			specs = append(specs, *current)
		}
		current = nil
	}
	for _, item := range parsed.Items {
		if item.Kind == conf.ItemComment || item.Kind == conf.ItemBlockClose {
			continue
		}
		if item.Key == "listener" {
			finish()
			header = strings.TrimSpace("listener " + strings.Join(item.Values, " "))
			current, problem = parseListenerHeader(item.Values)
			scope.open()
			continue
		}
		if !scope.owns(item) || problem != "" {
			continue
		}
		value := strings.Trim(strings.Join(item.Values, " "), `"`)
		if item.Key == "protocol" {
			protocol := listeners.Protocol(strings.ToLower(value))
			if !protocol.IsValid() {
				problem = fmt.Sprintf("protocol %s", value)
				continue
			}
			current.Protocols = append(current.Protocols, protocol)
			continue
		}
		if _, repeated := current.Options[item.Key]; repeated {
			problem = fmt.Sprintf("%s is repeated", item.Key)
			continue
		}
		if current.Options == nil {
			current.Options = map[string]string{}
		}
		current.Options[item.Key] = value
	}
	finish()
	return specs, skipped, nil
}

// parseListenerHeader reads "<port> [<bind address>]".
func parseListenerHeader(values []string) (*listeners.ListenerSpec, string) {
	spec := &listeners.ListenerSpec{Bind: "0.0.0.0"}
	if len(values) == 0 || len(values) > 2 {
		return spec, "not a port and an address"
	}
	port, err := strconv.Atoi(values[0])
	if err != nil || port < 1 || port > 65535 {
		return spec, "not a TCP port"
	}
	spec.Port = port
	if len(values) == 2 {
		if net.ParseIP(values[1]) == nil {
			return spec, "not bound to an IP address"
		}
		spec.Bind = values[1]
	}
	return spec, ""
}
