package main

// Container options, shared by one-off runs and managers.

// option is one container setting. It has two forms: a line in a quadlet, and
// flags for `podman run`.
type option struct {
	quadlet string
	flags   []string
}

func flags(opts []option) (out []string) {
	for _, o := range opts {
		out = append(out, o.flags...)
	}
	return
}

func volume(from, to string) option {
	return option{"Volume=" + from + ":" + to, []string{"-v", from + ":" + to}}
}

func tmpfs(at string) option {
	v := at + ":rw,nosuid,nodev,mode=1777"
	return option{"Tmpfs=" + v, []string{"--tmpfs", v}}
}

func workdir(dir string) option { return option{"WorkingDir=" + dir, []string{"-w", dir}} }

func envVar(name, value string) option {
	v := name + "=" + value
	return option{"Environment=" + v, []string{"-e", v}}
}

func envSecret(s secret) option {
	v := s.id + ",type=env,target=" + s.env
	return option{"Secret=" + v, []string{"--secret", v}}
}

// limits are what every container of ccs gets.
func limits(memory string) []option {
	return []option{
		{"UserNS=keep-id:uid=1000,gid=1000", []string{"--userns", "keep-id:uid=1000,gid=1000"}},
		{"User=1000", []string{"--user", "1000:1000"}},
		{"Group=1000", nil}, // in --user above
		{"DropCapability=all", []string{"--cap-drop", "ALL"}},
		{"NoNewPrivileges=true", []string{"--security-opt", "no-new-privileges"}},
		// SELinux would block the sockets; a no-op where it isn't in use.
		{"SecurityLabelDisable=true", []string{"--security-opt", "label=disable"}},
		{"PidsLimit=4096", []string{"--pids-limit", "4096"}},
		{"Timezone=local", []string{"--tz", "local"}},
		// A proxy set on the host would replace the one in the image.
		{"PodmanArgs=--http-proxy=false", []string{"--http-proxy=false"}},
		{"PodmanArgs=--memory=" + memory, []string{"--memory", memory}},
	}
}

// claudeOptions are for a container that runs Claude. state becomes its
// ~/.claude. In setup that is all writable; otherwise Claude can't change the
// settings, instructions and code that it loads from there. caches names the
// volumes that keep toolchains and downloads.
func claudeOptions(memory, state, sockets, caches string, setup bool, secrets []secret) []option {
	claude := chome + "/.claude"
	o := append(limits(memory),
		// No network at all: the only way out is the mounted sockets.
		option{"Network=none", []string{"--network", "none"}},
		volume(sockets, runDir+":ro"),
		volume(state, claude),
		volume(caches+"-mise", chome+"/.local/share/mise"),
		volume(caches+"-cache", chome+"/.cache"))
	if !setup {
		for _, f := range sharedPaths() {
			o = append(o, volume(state+"/"+f, claude+"/"+f+":ro"))
		}
		o = append(o, tmpfs(claude+"/"+pluginData))
	}
	for _, s := range secrets {
		o = append(o, envSecret(s))
	}
	return o
}
