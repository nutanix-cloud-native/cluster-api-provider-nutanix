/*
Copyright 2026 Nutanix

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package ei

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func debugDump(workDir string, tc Case, name, actual string, err error) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n%s\nactual: %s\nerror: %v\n\n", tc.ID, tc.Describe(), actual, err)
	raw, readErr := os.ReadFile(filepath.Join(workDir, "capx-manager.log"))
	if readErr != nil {
		fmt.Fprintf(&b, "capx log: %v\n", readErr)
		return b.String()
	}
	lines := strings.Split(string(raw), "\n")
	const keep = 80
	if len(lines) > keep {
		lines = lines[len(lines)-keep:]
	}
	b.WriteString("--- capx-manager.log (tail) ---\n")
	b.WriteString(strings.Join(lines, "\n"))
	b.WriteString("\n")
	return b.String()
}

type junitSuites struct {
	XMLName xml.Name     `xml:"testsuites"`
	Suites  []junitSuite `xml:"testsuite"`
}

type junitSuite struct {
	Name     string      `xml:"name,attr"`
	Tests    int         `xml:"tests,attr"`
	Failures int         `xml:"failures,attr"`
	Cases    []junitCase `xml:"testcase"`
}

type junitCase struct {
	Name    string        `xml:"name,attr"`
	Class   string        `xml:"classname,attr"`
	Failure *junitFailure `xml:"failure,omitempty"`
}

type junitFailure struct {
	Message string `xml:"message,attr"`
	Body    string `xml:",chardata"`
}

func writeReport(workDir string, results []Result) error {
	raw, err := json.MarshalIndent(results, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(workDir, "results.json"), append(raw, '\n'), 0o644); err != nil {
		return err
	}
	suite := junitSuite{Name: "capx-ei", Tests: len(results)}
	for _, r := range results {
		jc := junitCase{Name: r.ID + " " + r.Title, Class: "ei." + r.Class}
		if !r.Passed {
			suite.Failures++
			jc.Failure = &junitFailure{Message: r.Error, Body: r.Expected + "\n" + r.Actual + "\n" + r.Note}
		}
		suite.Cases = append(suite.Cases, jc)
	}
	out, err := xml.MarshalIndent(junitSuites{Suites: []junitSuite{suite}}, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(workDir, "junit.xml"), append([]byte(xml.Header), out...), 0o644)
}
