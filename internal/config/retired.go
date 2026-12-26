package config

import (
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

// retiredSetting is an option MCM accepted but never used. Setting it is not
// an error, so an existing deployment still starts, but MCM says at startup
// that it has no effect.
type retiredSetting struct {
	Env    string
	Path   string
	Advice string
}

var retiredSettings = []retiredSetting{
	{"MCM_AUTH_LOGIN_LOCKOUT_COOLDOWN", "auth.login_lockout.cooldown", "a source is blocked until its failed logins leave MCM_AUTH_LOGIN_LOCKOUT_WINDOW"},
	{"MCM_ALERTING_COOLDOWN", "alerting.cooldown", "MCM sends every alert; group repeated ones at the receiver"},
	{"MCM_MOSQUITTO_DATA_DIR", "mosquitto.data_dir", "the data directory is persistence_location in mosquitto.conf"},
	{"MCM_MOSQUITTO_DEPLOY_WORKDIR", "mosquitto.deploy.workdir", "MCM writes to the directories of the ACL and password file paths"},
}

func (r retiredSetting) warning(name string) string {
	return fmt.Sprintf("%s was removed and has no effect: %s. Delete it from the configuration", name, r.Advice)
}

func retiredSettingByEnv(name string) (retiredSetting, bool) {
	for _, r := range retiredSettings {
		if r.Env == name {
			return r, true
		}
	}
	return retiredSetting{}, false
}

// dropRetiredYAML removes the retired options from a configuration file, which
// the strict decoder would otherwise reject as unknown, and returns a warning
// for each. A file without them is returned as it is, so the line numbers of
// later errors still match it.
func dropRetiredYAML(data []byte) ([]byte, []string) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil || len(doc.Content) == 0 {
		return data, nil // the strict decoder reports the error
	}
	var warnings []string
	for _, r := range retiredSettings {
		if removeYAMLPath(doc.Content[0], strings.Split(r.Path, ".")) {
			warnings = append(warnings, r.warning(r.Path))
		}
	}
	if len(warnings) == 0 {
		return data, nil
	}
	cleaned, err := yaml.Marshal(&doc)
	if err != nil {
		return data, nil
	}
	return cleaned, warnings
}

func removeYAMLPath(node *yaml.Node, path []string) bool {
	if node.Kind != yaml.MappingNode {
		return false
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value != path[0] {
			continue
		}
		if len(path) > 1 {
			return removeYAMLPath(node.Content[i+1], path[1:])
		}
		node.Content = append(node.Content[:i], node.Content[i+2:]...)
		return true
	}
	return false
}
