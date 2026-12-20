package memlimit

import (
	"fmt"
	"path"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// DeploymentsDir holds a repository's deployment files.
const DeploymentsDir = ".config/qits"

var reVariantFile = regexp.MustCompile(`^deployments\.([a-z0-9][a-z0-9-]*)\.yml$`)

// IsDeploymentFile reports whether p is .config/qits/deployments.yml or a
// variant file, .config/qits/deployments.<variant>.yml, and names the variant
// ("" for the main file).
func IsDeploymentFile(p string) (variant string, ok bool) {
	if path.Dir(p) != DeploymentsDir {
		return "", false
	}
	base := path.Base(p)
	if base == "deployments.yml" {
		return "", true
	}
	if m := reVariantFile.FindStringSubmatch(base); m != nil {
		return m[1], true
	}
	return "", false
}

// DeploymentFile is what the rule reads of one deployment file.
type DeploymentFile struct {
	Path        string
	Application string
	// Memory is the declared limit as spelled, empty when the key is absent.
	Memory string
	// Problem says why the file or its memory value could not be read.
	Problem string
}

// ParseDeploymentFile reads application and memory from a deployment file.
// An absent application is the repository's name, as qits-deployments names
// it, and a variant's is the repository's name and the variant.
func ParseDeploymentFile(repository, p, content string) DeploymentFile {
	variant, _ := IsDeploymentFile(p)
	out := DeploymentFile{Path: p, Application: repository}
	if variant != "" {
		out.Application = repository + "-" + variant
	}
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(content), &doc); err != nil {
		out.Problem = fmt.Sprintf("%s does not parse: %v", p, err)
		return out
	}
	if v, ok := doc["application"]; ok {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			out.Application = strings.TrimSpace(s)
		}
	}
	if v, ok := doc["memory"]; ok && v != nil {
		out.Memory = strings.TrimSpace(fmt.Sprint(v))
		if _, err := ParseSize(out.Memory); err != nil {
			out.Problem = fmt.Sprintf("memory in %s: %v", p, err)
		}
	}
	return out
}
