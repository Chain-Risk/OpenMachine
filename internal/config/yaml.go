package config

import (
	"fmt"
	"strconv"
	"strings"
)

// ParseYAML parses a declarative .openmachine.yaml policy overlaid onto DefaultWorkspaceConfig
// without external YAML dependencies. Unknown keys and malformed values return line-numbered errors.
func ParseYAML(data []byte) (WorkspaceConfig, error) {
	cfg := DefaultWorkspaceConfig()
	rawLines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")

	section := ""
	sectionIndent := -1
	listKey := ""
	listIndent := -1

	for i, raw := range rawLines {
		lineNum := i + 1
		cleaned := stripYAMLComment(raw)
		if strings.TrimSpace(cleaned) == "" {
			continue
		}

		indent := countLeadingSpaces(cleaned)
		if strings.ContainsRune(cleaned[:indent], '\t') {
			return WorkspaceConfig{}, fmt.Errorf("line %d: tabs are not allowed for indentation", lineNum)
		}
		trimmed := strings.TrimSpace(cleaned)

		// Handle YAML block sequence items ("- value").
		if trimmed == "-" || strings.HasPrefix(trimmed, "- ") {
			if listKey == "" || indent < listIndent {
				return WorkspaceConfig{}, fmt.Errorf("line %d: unexpected list item %q", lineNum, trimmed)
			}
			item := strings.TrimSpace(strings.TrimPrefix(trimmed, "-"))
			if err := appendListItem(&cfg, listKey, item, lineNum); err != nil {
				return WorkspaceConfig{}, err
			}
			continue
		}

		// Close active list/section when indentation decreases.
		if listKey != "" && indent <= listIndent {
			// If indent == listIndent and line is not a list item, the list has ended.
			listKey = ""
			listIndent = -1
		}
		if section != "" && indent <= sectionIndent {
			section = ""
			sectionIndent = -1
		}

		key, val, hasVal := splitYAMLKeyValue(trimmed)
		if !hasVal {
			return WorkspaceConfig{}, fmt.Errorf("line %d: expected key: value pair, got %q", lineNum, trimmed)
		}

		fullKey := key
		if section != "" {
			fullKey = section + "." + key
		}

		if val == "" {
			switch fullKey {
			case "idle_policy":
				section = "idle_policy"
				sectionIndent = indent
				listKey = ""
				listIndent = -1
			case "schedule":
				if cfg.Schedule == nil {
					cfg.Schedule = &ScheduleConfig{}
				}
				section = "schedule"
				sectionIndent = indent
				listKey = ""
				listIndent = -1
			case "packages":
				cfg.Packages = []string{}
				listKey = "packages"
				listIndent = indent
			case "idle_policy.keep_alive_ports":
				cfg.IdlePolicy.KeepAlivePorts = []int{}
				listKey = "idle_policy.keep_alive_ports"
				listIndent = indent
			case "idle_policy.keep_alive_processes":
				cfg.IdlePolicy.KeepAliveProcesses = []string{}
				listKey = "idle_policy.keep_alive_processes"
				listIndent = indent
			default:
				return WorkspaceConfig{}, fmt.Errorf("line %d: unknown or empty key %q", lineNum, fullKey)
			}
			continue
		}

		if err := assignField(&cfg, fullKey, val, lineNum); err != nil {
			return WorkspaceConfig{}, err
		}
	}

	if err := cfg.Validate(); err != nil {
		return WorkspaceConfig{}, err
	}
	return cfg, nil
}

func assignField(cfg *WorkspaceConfig, fullKey, rawVal string, lineNum int) error {
	switch fullKey {
	case "version":
		s, err := parseYAMLScalarString(rawVal)
		if err != nil {
			return fmt.Errorf("line %d: %s: %w", lineNum, fullKey, err)
		}
		cfg.Version = s
	case "profile":
		s, err := parseYAMLScalarString(rawVal)
		if err != nil {
			return fmt.Errorf("line %d: %s: %w", lineNum, fullKey, err)
		}
		cfg.Profile = s
	case "vcpu_count":
		n, err := parseYAMLInt(rawVal)
		if err != nil {
			return fmt.Errorf("line %d: %s: %w", lineNum, fullKey, err)
		}
		cfg.VCPUCount = n
	case "mem_size_mib":
		n, err := parseYAMLInt(rawVal)
		if err != nil {
			return fmt.Errorf("line %d: %s: %w", lineNum, fullKey, err)
		}
		cfg.MemSizeMiB = n
	case "home_size_mb":
		n, err := parseYAMLInt(rawVal)
		if err != nil {
			return fmt.Errorf("line %d: %s: %w", lineNum, fullKey, err)
		}
		cfg.HomeSizeMB = int64(n)
	case "ephemeral":
		b, err := parseYAMLBool(rawVal)
		if err != nil {
			return fmt.Errorf("line %d: %s: %w", lineNum, fullKey, err)
		}
		cfg.Ephemeral = b
	case "packages":
		items, err := parseYAMLFlowList(rawVal)
		if err != nil {
			return fmt.Errorf("line %d: %s: %w", lineNum, fullKey, err)
		}
		cfg.Packages = items
	case "idle_policy.timeout_minutes":
		n, err := parseYAMLInt(rawVal)
		if err != nil {
			return fmt.Errorf("line %d: %s: %w", lineNum, fullKey, err)
		}
		cfg.IdlePolicy.TimeoutMinutes = n
	case "idle_policy.countdown_seconds":
		n, err := parseYAMLInt(rawVal)
		if err != nil {
			return fmt.Errorf("line %d: %s: %w", lineNum, fullKey, err)
		}
		cfg.IdlePolicy.CountdownSeconds = n
	case "idle_policy.keep_alive_ports":
		items, err := parseYAMLFlowList(rawVal)
		if err != nil {
			return fmt.Errorf("line %d: %s: %w", lineNum, fullKey, err)
		}
		ports := make([]int, 0, len(items))
		for _, item := range items {
			p, err := strconv.Atoi(item)
			if err != nil {
				return fmt.Errorf("line %d: %s: invalid port %q", lineNum, fullKey, item)
			}
			ports = append(ports, p)
		}
		cfg.IdlePolicy.KeepAlivePorts = ports
	case "idle_policy.keep_alive_processes":
		items, err := parseYAMLFlowList(rawVal)
		if err != nil {
			return fmt.Errorf("line %d: %s: %w", lineNum, fullKey, err)
		}
		cfg.IdlePolicy.KeepAliveProcesses = items
	case "idle_policy.auto_wake_on_http":
		b, err := parseYAMLBool(rawVal)
		if err != nil {
			return fmt.Errorf("line %d: %s: %w", lineNum, fullKey, err)
		}
		cfg.IdlePolicy.AutoWakeOnHTTP = b
	case "schedule.sleep_at":
		if cfg.Schedule == nil {
			cfg.Schedule = &ScheduleConfig{}
		}
		s, err := parseYAMLScalarString(rawVal)
		if err != nil {
			return fmt.Errorf("line %d: %s: %w", lineNum, fullKey, err)
		}
		cfg.Schedule.SleepAt = s
	case "schedule.wake_at":
		if cfg.Schedule == nil {
			cfg.Schedule = &ScheduleConfig{}
		}
		s, err := parseYAMLScalarString(rawVal)
		if err != nil {
			return fmt.Errorf("line %d: %s: %w", lineNum, fullKey, err)
		}
		cfg.Schedule.WakeAt = s
	case "schedule.timezone":
		if cfg.Schedule == nil {
			cfg.Schedule = &ScheduleConfig{}
		}
		s, err := parseYAMLScalarString(rawVal)
		if err != nil {
			return fmt.Errorf("line %d: %s: %w", lineNum, fullKey, err)
		}
		cfg.Schedule.Timezone = s
	case "schedule.weekends_off":
		if cfg.Schedule == nil {
			cfg.Schedule = &ScheduleConfig{}
		}
		b, err := parseYAMLBool(rawVal)
		if err != nil {
			return fmt.Errorf("line %d: %s: %w", lineNum, fullKey, err)
		}
		cfg.Schedule.WeekendsOff = b
	default:
		return fmt.Errorf("line %d: unknown field %q", lineNum, fullKey)
	}
	return nil
}

func appendListItem(cfg *WorkspaceConfig, listKey, rawItem string, lineNum int) error {
	switch listKey {
	case "packages":
		s, err := parseYAMLScalarString(rawItem)
		if err != nil {
			return fmt.Errorf("line %d: %s: %w", lineNum, listKey, err)
		}
		cfg.Packages = append(cfg.Packages, s)
	case "idle_policy.keep_alive_processes":
		s, err := parseYAMLScalarString(rawItem)
		if err != nil {
			return fmt.Errorf("line %d: %s: %w", lineNum, listKey, err)
		}
		cfg.IdlePolicy.KeepAliveProcesses = append(cfg.IdlePolicy.KeepAliveProcesses, s)
	case "idle_policy.keep_alive_ports":
		p, err := parseYAMLInt(rawItem)
		if err != nil {
			return fmt.Errorf("line %d: %s: %w", lineNum, listKey, err)
		}
		cfg.IdlePolicy.KeepAlivePorts = append(cfg.IdlePolicy.KeepAlivePorts, p)
	default:
		return fmt.Errorf("line %d: unexpected list key %q", lineNum, listKey)
	}
	return nil
}

func stripYAMLComment(line string) string {
	var inSingle, inDouble bool
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
		} else if ch == '"' && !inSingle && (i == 0 || line[i-1] != '\\') {
			inDouble = !inDouble
		} else if ch == '#' && !inSingle && !inDouble {
			if i == 0 || line[i-1] == ' ' || line[i-1] == '\t' {
				return line[:i]
			}
		}
	}
	return line
}

func countLeadingSpaces(line string) int {
	n := 0
	for n < len(line) && (line[n] == ' ' || line[n] == '\t') {
		n++
	}
	return n
}

func splitYAMLKeyValue(line string) (key, val string, ok bool) {
	idx := strings.IndexByte(line, ':')
	if idx <= 0 {
		return "", "", false
	}
	key = strings.TrimSpace(line[:idx])
	val = strings.TrimSpace(line[idx+1:])
	return key, val, key != ""
}

func parseYAMLScalarString(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		return strconv.Unquote(raw)
	}
	if len(raw) >= 2 && raw[0] == '\'' && raw[len(raw)-1] == '\'' {
		return strings.ReplaceAll(raw[1:len(raw)-1], "''", "'"), nil
	}
	return raw, nil
}

func parseYAMLInt(raw string) (int, error) {
	s, err := parseYAMLScalarString(raw)
	if err != nil {
		return 0, err
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("expected integer, got %q", raw)
	}
	return n, nil
}

func parseYAMLBool(raw string) (bool, error) {
	s, err := parseYAMLScalarString(raw)
	if err != nil {
		return false, err
	}
	switch strings.ToLower(s) {
	case "true", "yes":
		return true, nil
	case "false", "no":
		return false, nil
	default:
		return false, fmt.Errorf("expected boolean, got %q", raw)
	}
}

func parseYAMLFlowList(raw string) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if !strings.HasPrefix(raw, "[") || !strings.HasSuffix(raw, "]") {
		return nil, fmt.Errorf("expected flow list [...], got %q", raw)
	}
	inner := strings.TrimSpace(raw[1 : len(raw)-1])
	if inner == "" {
		return []string{}, nil
	}
	var out []string
	var cur strings.Builder
	var inSingle, inDouble bool
	for i := 0; i < len(inner); i++ {
		ch := inner[i]
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			cur.WriteByte(ch)
		} else if ch == '"' && !inSingle && (i == 0 || inner[i-1] != '\\') {
			inDouble = !inDouble
			cur.WriteByte(ch)
		} else if ch == ',' && !inSingle && !inDouble {
			s, err := parseYAMLScalarString(cur.String())
			if err != nil {
				return nil, err
			}
			out = append(out, s)
			cur.Reset()
		} else {
			cur.WriteByte(ch)
		}
	}
	if inSingle || inDouble {
		return nil, fmt.Errorf("unterminated quote in list %q", raw)
	}
	s, err := parseYAMLScalarString(cur.String())
	if err != nil {
		return nil, err
	}
	out = append(out, s)
	return out, nil
}
