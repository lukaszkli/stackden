package guard

import (
	"strings"
	"testing"
)

func TestFindSeesVariables(t *testing.T) {
	for command, want := range map[string]bool{
		"FOO=1 docker compose up": true, "docker compose up": false, "FOO=1 bash -c 'docker compose up'": true, "FOO=1; docker compose up": false,
		"env FOO=1 docker compose up": true, "sudo FOO=1 docker compose up": true, "env -i docker compose up": false,
		"export FOO=1; docker compose up": true, "FOO=1; export FOO && bash -c 'docker compose up'": true, "(export FOO=1); docker compose up": false,
		"set -a; . ./dev.env; set +a; docker compose up": true, "source x && docker compose up": true, "set -o allexport; docker compose up": true,
		"set -eu -o pipefail; docker compose up": false, "set -- a; docker compose up": false,
	} {
		if hits := Find(command, "/x"); len(hits) != 1 || hits[0].Env != want {
			t.Errorf("%s: %+v", command, hits)
		}
	}
}

func TestFindSeesHowItWasTyped(t *testing.T) {
	for command, want := range map[string]Hit{
		"docker compose up":                                 {Dir: "/x", Cwd: "/x", Name: "docker compose"},
		"sudo -u me /usr/bin/docker compose up":             {Dir: "/x", Cwd: "/x", Name: "/usr/bin/docker compose", Sudo: true},
		"sudo bash -c 'docker-compose up'":                  {Dir: "/x", Cwd: "/x", Name: "docker-compose", Sudo: true},
		"docker --log-level debug compose up":               {Dir: "/x", Cwd: "/x", Name: "docker --log-level debug compose"},
		"docker compose -f shop/compose.yaml up":            {Dir: "/x/shop", Cwd: "/x", Name: "docker compose"},
		"cd $D && docker compose --project-directory /y up": {Dir: "/y", Cwd: "", Name: "docker compose"},
	} {
		hits := Find(command, "/x")
		if len(hits) != 1 {
			t.Errorf("%s: %+v", command, hits)
			continue
		}
		h := hits[0]
		if h.Dir != want.Dir || h.Cwd != want.Cwd || h.Name != want.Name || h.Sudo != want.Sudo {
			t.Errorf("%s: %+v", command, h)
		}
	}
}

func TestFind(t *testing.T) {
	const cwd = "/home/me/shop"
	t.Setenv("HOME", "/home/me")
	tests := []struct {
		command string
		want    string // "dir: command", joined with " | "; empty means nothing found
	}{
		{"docker compose up -d", cwd + ": docker compose up -d"},
		{"docker-compose up", cwd + ": docker-compose up"},
		{"docker compose ps", cwd + ": docker compose ps"},
		{"docker compose logs run", cwd + ": docker compose logs run"},
		{"sudo -u me docker compose up", cwd + ": docker compose up"},
		{"timeout -k 5 60 docker compose up", cwd + ": docker compose up"},
		{"FOO=1 docker compose up", cwd + ": docker compose up"},
		{"cd api && docker compose up -d", cwd + "/api: docker compose up -d"},
		{"(cd api; docker compose up); docker compose down", cwd + "/api: docker compose up | " + cwd + ": docker compose down"},
		{"cd /srv/other && docker compose up", "/srv/other: docker compose up"},
		{"cd ~/other && docker compose up", "/home/me/other: docker compose up"},
		{"cd && docker compose up", "/home/me: docker compose up"},
		{"cd '~/x' && docker compose up", cwd + "/~/x: docker compose up"},
		{"docker compose -f ~/other/compose.yaml up", "/home/me/other: docker compose -f /home/me/other/compose.yaml up"},
		{"docker compose --project-directory ~/other up", "/home/me/other: docker compose --project-directory /home/me/other up"},
		{"docker compose -f ~somebody/compose.yaml up; cd ~somebody; docker compose up", ""},
		{"pushd /srv/a && docker compose up; popd; docker compose down", "/srv/a: docker compose up | " + cwd + ": docker compose down"},
		{"pushd /a; pushd b; pushd; docker compose up; popd; docker compose ps", "/a: docker compose up | /a/b: docker compose ps"},
		{"popd; docker compose up", ""},
		{"pushd +1; docker compose up", ""},
		{"bash -lc 'cd api && docker compose up'", cwd + "/api: docker compose up"},
		{`bash -c "docker compose exec db psql -c \"select 1\""`, cwd + `: docker compose exec db psql -c select 1`},
		{"docker compose -f infra/compose.yml up", cwd + "/infra: docker compose -f infra/compose.yml up"},
		{"docker compose -f compose.yaml -f ../shared/dev.yaml up", cwd + ": docker compose -f compose.yaml -f ../shared/dev.yaml up"},
		{"docker compose --project-directory . -f/srv/a/x.yaml up", cwd + ": docker compose --project-directory . -f/srv/a/x.yaml up"},
		{"docker compose -f/srv/a/x.yaml -p a up", "/srv/a: docker compose -f/srv/a/x.yaml -p a up"},
		{"docker compose --profile dev up $SERVICES", cwd + ": docker compose --profile dev up $SERVICES"},
		{"if true; then docker compose up; fi", cwd + ": docker compose up"},
		{"docker compose up -d 2>&1 | tail -5", cwd + ": docker compose up -d"},

		{"stackden exec docker compose up -d", ""},
		{`stackden exec bash -lc "cd api && docker compose up -d"`, ""},
		{"stackden exec 'cd api && docker compose up'", ""},
		{"docker compose version", ""},
		{"docker compose config --services", ""},
		{"docker compose up --help", ""},
		{"docker --context remote compose up", ""},
		{"docker -H ssh://box compose up", ""},
		{"DOCKER_HOST=ssh://box docker compose up", ""},
		{"STACKDEN_GUARD=off docker compose up", ""},
		{"env STACKDEN_GUARD=off docker compose up", ""},
		{"env DOCKER_CONTEXT=remote docker compose up", ""},
		{"export DOCKER_HOST=ssh://box; docker compose ps", ""},
		{"export STACKDEN_GUARD=off && cd api && docker compose up", ""},
		{"DOCKER_HOST=ssh://box; export DOCKER_HOST; docker compose ps", ""},
		{"(export DOCKER_HOST=ssh://box; docker compose ps); docker compose up", cwd + ": docker compose up"},
		{"DOCKER_HOST=ssh://box docker compose ps; docker compose up", cwd + ": docker compose up"},
		{"cd \"$DIR\" && docker compose up", ""},
		{"git commit -m 'run docker compose up first'", ""},
		{"echo docker compose up", ""},
		{"grep -r 'docker compose up' docs", ""},
		{"cat <<'E'\ndocker compose up\nE", ""},
		{"docker ps", ""},
		{"docker run alpine", ""},
		{"docker compose up 'unterminated", ""},
	}
	for _, tt := range tests {
		var got []string
		for _, h := range Find(tt.command, cwd) {
			got = append(got, h.Dir+": "+strings.Join(h.Args, " "))
		}
		if s := strings.Join(got, " | "); s != tt.want {
			t.Errorf("%s\n got  %q\n want %q", tt.command, s, tt.want)
		}
	}
}
