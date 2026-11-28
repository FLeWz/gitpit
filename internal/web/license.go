package web

import (
	"strings"
)

// detectLicense identifies common licences by distinctive phrases of the (whitespace/case-normalised) text;
// "" means unknown. shortcut: phrase matching, not a similarity score; upgrade if misdetections show up.
func detectLicense(text string) string {
	t := strings.ToLower(strings.Join(strings.Fields(strings.ReplaceAll(text, ",", "")), " "))
	head := t[:min(len(t), 400)]
	has := func(s ...string) bool {
		for _, x := range s {
			if !strings.Contains(t, x) {
				return false
			}
		}
		return true
	}
	switch {
	case strings.Contains(head, "gnu affero general public license"):
		return "AGPL-3.0"
	case strings.Contains(head, "gnu lesser general public license") && strings.Contains(head, "version 3"):
		return "LGPL-3.0"
	case strings.Contains(head, "gnu lesser general public license") || strings.Contains(head, "gnu library general public license"):
		return "LGPL-2.1"
	case strings.Contains(head, "gnu general public license") && strings.Contains(head, "version 3"):
		return "GPL-3.0"
	case strings.Contains(head, "gnu general public license") && strings.Contains(head, "version 2"):
		return "GPL-2.0"
	case has("apache license", "version 2.0", "www.apache.org/licenses"):
		return "Apache-2.0"
	case has("mozilla public license version 2.0"):
		return "MPL-2.0"
	case has("this is free and unencumbered software released into the public domain"):
		return "Unlicense"
	case has("permission is hereby granted free of charge to any person obtaining a copy", "to deal in the software without restriction"):
		return "MIT"
	case has("permission to use copy modify and/or distribute this software for any purpose with or without fee is hereby granted"):
		return "ISC"
	case has("redistribution and use in source and binary forms with or without modification are permitted provided that the following conditions are met"):
		if has("neither the name of") {
			return "BSD-3-Clause"
		}
		return "BSD-2-Clause"
	}
	return ""
}

var licenseFiles = map[string]bool{"license": true, "license.md": true, "license.txt": true, "licence": true, "licence.md": true, "licence.txt": true, "copying": true, "copying.md": true, "copying.txt": true}
