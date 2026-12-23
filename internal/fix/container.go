package fix

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/mella7/kubisect/internal/verdict"

	"github.com/mella7/kubisect/internal/manifest"
)

// writableFolder answers a read-only filesystem with an empty volume where the program needs
// to write, instead of giving up the protection.
func writableFolder(c Case) []Candidate {
	folder := folderToOpen(c.Symptom.Log)
	if folder == "" || manifest.At(c.container(), "securityContext", "readOnlyRootFilesystem") != true {
		return nil
	}
	return []Candidate{c.withWritable([]string{folder})}
}

func (c Case) withWritable(folders []string) Candidate {
	return Candidate{
		Title: "Keep the filesystem read-only, but make " + enumerate(folders) + " writable",
		Config: c.edit(func(pod, container map[string]any) {
			for _, folder := range folders {
				name := "writable" + strings.Trim(strings.Map(func(r rune) rune {
					if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
						return r
					}
					return '-'
				}, strings.ToLower(folder)), " ")
				name = strings.TrimRight(name[:min(len(name), 60)], "-")
				pod["volumes"] = append(list(pod, "volumes"), map[string]any{"name": name, "emptyDir": map[string]any{}})
				container["volumeMounts"] = append(list(container, "volumeMounts"), map[string]any{"name": name, "mountPath": folder})
			}
		}),
		Improve: func(left verdict.Failure) *Candidate {
			next := folderToOpen(left.Log)
			if next == "" || slices.Contains(folders, next) || len(folders) >= 6 {
				return nil
			}
			better := c.withWritable(append(slices.Clone(folders), next))
			return &better
		},
	}
}

var (
	saysReadOnly = regexp.MustCompile(`(?i)read-only file ?system|\bEROFS\b`)
	makesFolder  = regexp.MustCompile(`(?i)mkdir|create directory|mkdtemp`)
	// anyPath does not match dates such as 2026/12/22, where the slash follows a digit.
	anyPath = regexp.MustCompile("(?:^|[\\s'\"(=:`])(/[A-Za-z0-9_.][^\\s'\"`:,;()]*)")
)

// folderToOpen finds the folder the program wanted to write to.
func folderToOpen(log []string) string {
	for _, line := range slices.Backward(log) {
		if strings.Contains(line, "No usable temporary directory") { // Python
			return "/tmp"
		}
		if !saysReadOnly.MatchString(line) {
			continue
		}
		paths := anyPath.FindAllStringSubmatch(line, -1)
		if len(paths) == 0 {
			continue
		}
		target := path.Clean(paths[len(paths)-1][1])
		if strings.HasPrefix(target, "/tmp/") { // names in there are often random
			return "/tmp"
		}
		folder := path.Dir(target)
		if makesFolder.MatchString(line) && (holdsFiles(folder) || !isScratch(target)) {
			return target
		}
		if !holdsFiles(folder) {
			return folder
		}
	}
	return ""
}

// holdsFiles tells whether images usually have something in this folder that an empty volume
// would hide.
func holdsFiles(folder string) bool {
	return path.Dir(folder) == "/" && (folder == "/" || folder == "/var" || !isScratch(folder))
}

// isScratch tells whether a path is where programs keep data, and not themselves.
func isScratch(target string) bool {
	top, _, _ := strings.Cut(strings.TrimPrefix(target, "/"), "/")
	return slices.Contains([]string{"tmp", "var", "run", "data", "cache", "log", "logs", "home", "root", "mnt", "storage"}, top)
}

// moreMemory doubles the limit until the program fits.
func moreMemory(c Case) []Candidate {
	if c.Symptom.Class != verdict.OutOfMemory {
		return nil
	}
	limit, err := resource.ParseQuantity(manifest.Text(c.container(), "resources", "limits", "memory"))
	if err != nil {
		return nil
	}
	return []Candidate{c.withMemory(limit, 2)}
}

func (c Case) withMemory(was resource.Quantity, times int64) Candidate {
	limit := resource.NewQuantity(was.Value()*times, resource.BinarySI).String()
	return Candidate{
		Title: fmt.Sprintf("Raise the memory limit of %s from %s to %s", c.Symptom.Container, was.String(), limit),
		Config: c.edit(func(_, container map[string]any) {
			child(child(container, "resources"), "limits")["memory"] = limit
		}),
		Improve: func(left verdict.Failure) *Candidate {
			if left.Class != verdict.OutOfMemory || times >= 16 {
				return nil
			}
			better := c.withMemory(was, 2*times)
			return &better
		},
	}
}

// otherProbePort points a probe at the ports the container says it opens.
func otherProbePort(c Case) []Candidate {
	probe := map[verdict.Class]string{
		verdict.Readiness: "readinessProbe", verdict.Liveness: "livenessProbe", verdict.Startup: "startupProbe",
	}[c.Symptom.Class]
	if probe == "" || !c.touches(probe, "ports") {
		return nil
	}
	container := c.container()
	var all []Candidate
	for _, how := range []string{"httpGet", "tcpSocket", "grpc"} {
		current := manifest.Text(container, probe, how, "port")
		if current == "" {
			continue
		}
		for _, port := range manifest.Maps(container, "ports") {
			number := port["containerPort"]
			if fmt.Sprint(number) == current || manifest.Text(port, "name") == current || len(all) == 3 {
				continue
			}
			all = append(all, Candidate{
				Title: fmt.Sprintf("Let the %s of %s ask port %v, which the container opens", probe, c.Symptom.Container, number),
				Config: c.edit(func(_, container map[string]any) {
					manifest.Map(container, probe, how)["port"] = number
				}),
			})
		}
	}
	return all
}

// startupProbe gives a slow program time, without making the liveness probe slower for the
// rest of its life.
func startupProbe(c Case) []Candidate {
	container := c.container()
	liveness := manifest.Map(container, "livenessProbe")
	if c.Symptom.Class != verdict.Liveness || liveness == nil || container["startupProbe"] != nil || !c.touches("livenessProbe", "startupProbe") {
		return nil
	}
	return []Candidate{{
		Title: "Give " + c.Symptom.Container + " up to a minute to start with a startupProbe",
		Config: c.edit(func(_, container map[string]any) {
			probe := map[string]any{"periodSeconds": int64(2), "failureThreshold": int64(30)}
			for _, how := range []string{"httpGet", "tcpSocket", "grpc", "exec"} {
				if handler := manifest.Map(container, "livenessProbe", how); handler != nil {
					probe[how] = manifest.DeepCopy(handler)
				}
			}
			container["startupProbe"] = probe
		}),
	}}
}

// user is any user but root. Images rarely know it, which is fine for most programs.
const user = 10001

var needsUser = regexp.MustCompile(`image will run as root|non-numeric user`)

func otherUser(c Case) []Candidate {
	if c.Symptom.Class != verdict.Start || !needsUser.MatchString(c.Symptom.Message) {
		return nil
	}
	return []Candidate{{
		Title: fmt.Sprintf("Run %s as user %d instead of root", c.Symptom.Container, user),
		Config: c.edit(func(_, container map[string]any) {
			child(container, "securityContext")["runAsUser"] = int64(user)
		}),
	}}
}

// podSecurity adds what the "restricted" and "baseline" levels ask for in their message.
func podSecurity(c Case) []Candidate {
	if c.Symptom.Class != verdict.Blocked || !strings.Contains(c.Symptom.Message, "violates PodSecurity") {
		return nil
	}
	asksFor := func(what string) bool { return strings.Contains(c.Symptom.Message, what) }
	comply := func(asUser bool) *manifest.Set {
		return c.edit(func(_, container map[string]any) {
			settings := child(container, "securityContext")
			if asksFor("allowPrivilegeEscalation") {
				settings["allowPrivilegeEscalation"] = false
			}
			if asksFor("capabilities") {
				settings["capabilities"] = map[string]any{"drop": []any{"ALL"}}
			}
			if asksFor("runAsNonRoot") {
				settings["runAsNonRoot"] = true
			}
			if asksFor("seccompProfile") {
				settings["seccompProfile"] = map[string]any{"type": "RuntimeDefault"}
			}
			if asUser {
				settings["runAsUser"] = int64(user)
			}
		})
	}
	title := "Give the pods of " + c.Symptom.Workload + " the security settings that the namespace requires"
	return []Candidate{{
		Title:  title,
		Config: comply(false),
		Improve: func(left verdict.Failure) *Candidate {
			if left.Class != verdict.Start || !needsUser.MatchString(left.Message) {
				return nil
			}
			return &Candidate{Title: fmt.Sprintf("%s, and run them as user %d", title, user), Config: comply(true)}
		},
	}}
}
