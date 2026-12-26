package conf

import "strings"

// SecretMask replaces the value of a secret directive.
const SecretMask = "********"

// IsSecretDirective reports whether the value of a directive is a credential:
// the passwords and the pre-shared key of a bridge, or a plugin option named
// like one.
func IsSecretDirective(key string) bool {
	return (strings.Contains(key, "password") && key != "password_file") ||
		strings.Contains(key, "secret") || strings.Contains(key, "token") || key == "bridge_psk"
}

// RedactSecrets replaces the value of every secret directive of a rendered
// configuration or of a unified diff.
//
// Mosquitto reads these credentials from the file, so the file and the stored
// revision keep the real value. What the API returns never does.
func RedactSecrets(body string) string {
	lines := strings.Split(body, "\n")
	for i, line := range lines {
		// A diff marks every line with "-", "+" or a space, and a directive
		// that is commented out still shows its value.
		directive := strings.TrimLeft(line, " \t+-#")
		fields := strings.Fields(directive)
		if len(fields) < 2 || !IsSecretDirective(fields[0]) {
			continue
		}
		prefix := line[:len(line)-len(directive)]
		// In a comment, a word such as "password" is prose; a directive
		// name has an underscore.
		if strings.Contains(prefix, "#") && !strings.Contains(fields[0], "_") {
			continue
		}
		lines[i] = prefix + fields[0] + " " + SecretMask
	}
	return strings.Join(lines, "\n")
}
