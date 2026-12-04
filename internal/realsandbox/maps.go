package realsandbox

import (
	"fmt"
	"slices"
	"strings"
)

// rbdWrapper is the script the sandbox's rbd is: the host's rbd at hostRBD, run through
// enter (nsenter into the host's network and mount namespaces, or nothing for a test). A
// command other than a map is that rbd, exec'd. A map is run and its device passed on as rbd
// printed it, with its exit status; and recorded in the log at logPath, first its intent and,
// once it mapped, the device it printed beside the command, for the sandbox's teardown to
// unmap what an inner run that never ran its cleanups left (mapsToUndo).
func rbdWrapper(enter []string, hostRBD, logPath string) string {
	run := strings.Join(append(slices.Clone(enter), hostRBD), " ")

	return "#!/bin/sh\n" +
		"case \" $* \" in\n" +
		"*\" map \"*) ;;\n" +
		"*) exec " + run + " \"$@\" ;;\n" +
		"esac\n" +
		"printf 'intent\\t%s\\n' \"$*\" >> '" + logPath + "'\n" +
		"out=$(" + run + " \"$@\")\n" +
		"status=$?\n" +
		"if [ -n \"$out\" ]; then printf '%s\\n' \"$out\"; fi\n" +
		"if [ \"$status\" -eq 0 ]; then\n" +
		"\tprintf 'mapped\\t%s\\t%s\\n' \"$(printf '%s\\n' \"$out\" | tail -n 1)\" \"$*\" >> '" + logPath + "'\n" +
		"fi\n" +
		"exit \"$status\"\n"
}

// mappedDevice is one kernel mapping, as `rbd device list --format json` lists it.
type mappedDevice struct {
	Pool      string `json:"pool"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Snap      string `json:"snap"`
	Device    string `json:"device"`
}

// specs are the ways a map command names the image d maps.
func (d mappedDevice) specs() []string {
	image := d.Pool + "/" + d.Name
	if d.Namespace != "" {
		image = d.Pool + "/" + d.Namespace + "/" + d.Name
	}

	if d.Snap != "" && d.Snap != "-" {
		return []string{image + "@" + d.Snap}
	}

	return []string{image}
}

// mapsToUndo reads the wrapper's log against the host's mappings, listed: the devices to
// unmap, each one a map this run recorded, by its device, that the listing shows still
// mapping the very image the recorded command named; and what is left for a person, said:
// a recorded device that maps another image now, and an intent with no device recorded (a
// map killed before it said what it mapped). Nothing is ever undone by a name alone, nor a
// device this run did not record.
func mapsToUndo(log string, listing []mappedDevice) ([]string, []string) {
	var (
		undo, left []string
		intents    = map[string]int{}
		mapped     = map[string]int{}
	)

	for _, line := range strings.Split(log, "\n") {
		kind, rest, _ := strings.Cut(line, "\t")

		switch kind {
		case "intent":
			intents[rest]++
		case "mapped":
			device, command, ok := strings.Cut(rest, "\t")
			if !ok {
				left = append(left, fmt.Sprintf("a map whose record could not be read: %q", line))

				continue
			}

			mapped[command]++

			at := slices.IndexFunc(listing, func(d mappedDevice) bool { return d.Device == device })
			if device == "" || at < 0 {
				continue
			}

			args := strings.Fields(command)
			if slices.ContainsFunc(listing[at].specs(), func(spec string) bool { return slices.Contains(args, spec) }) {
				if !slices.Contains(undo, device) {
					undo = append(undo, device)
				}

				continue
			}

			left = append(left, fmt.Sprintf("%s maps %s now, not what `rbd %s` mapped, so it is left", device,
				listing[at].specs()[0], command))
		}
	}

	for command, n := range intents {
		if n > mapped[command] {
			left = append(left, fmt.Sprintf("`rbd %s` never said what it mapped, so a device it may have mapped "+
				"is left: see `rbd device list`", command))
		}
	}

	slices.Sort(left)

	return undo, left
}
