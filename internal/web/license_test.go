package web

import "testing"

const mitText = `MIT License

Copyright (c) 2026 Ada

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND.
`

func TestDetectLicense(t *testing.T) {
	bsd := "Redistribution and use in source and binary forms, with or without\nmodification, are permitted provided that the following conditions are met:\n1. Redistributions of source code must retain the above copyright notice.\n"
	for name, c := range map[string]struct{ text, want string }{
		"mit":       {mitText, "MIT"},
		"mit-ws":    {"  \n" + "PERMISSION IS HEREBY GRANTED,   FREE OF CHARGE, TO ANY PERSON OBTAINING A COPY ... to deal in the Software without restriction", "MIT"},
		"apache":    {"                                 Apache License\n                           Version 2.0, January 2004\n                        http://www.apache.org/licenses/\n", "Apache-2.0"},
		"gpl3":      {"                    GNU GENERAL PUBLIC LICENSE\n                       Version 3, 29 June 2007\n", "GPL-3.0"},
		"gpl2":      {"GNU GENERAL PUBLIC LICENSE\nVersion 2, June 1991\n", "GPL-2.0"},
		"lgpl3":     {"GNU LESSER GENERAL PUBLIC LICENSE\nVersion 3, 29 June 2007\n... GNU General Public License ...", "LGPL-3.0"},
		"lgpl21":    {"GNU LESSER GENERAL PUBLIC LICENSE\nVersion 2.1, February 1999\n", "LGPL-2.1"},
		"agpl":      {"GNU AFFERO GENERAL PUBLIC LICENSE\nVersion 3, 19 November 2007\n", "AGPL-3.0"},
		"bsd2":      {bsd, "BSD-2-Clause"},
		"bsd3":      {bsd + "3. Neither the name of the copyright holder nor the names of its contributors may be used", "BSD-3-Clause"},
		"isc":       {"Permission to use, copy, modify, and/or distribute this software for any purpose with or without fee is hereby granted, provided", "ISC"},
		"mpl":       {"Mozilla Public License Version 2.0\n==================================", "MPL-2.0"},
		"unlicense": {"This is free and unencumbered software released into the public domain.", "Unlicense"},
		"unknown":   {"All rights reserved. Do whatever my lawyer says.", ""},
		"just-mit":  {"MIT\n", ""},
		"empty":     {"", ""},
	} {
		if got := detectLicense(c.text); got != c.want {
			t.Errorf("%s: got %q want %q", name, got, c.want)
		}
	}
}
