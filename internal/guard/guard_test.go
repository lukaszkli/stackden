package guard

import (
	"strings"
	"testing"
)

func TestFindSeesVariables(t *testing.T) {
	for command, want := range map[string]bool{"FOO=1 docker compose up": true, "docker compose up": false, "FOO=1 bash -c 'docker compose up'": true, "FOO=1; docker compose up": false} {
		if hits := Find(command, "/x"); len(hits) != 1 || hits[0].Env != want {
			t.Errorf("%s: %+v", command, hits)
		}
	}
}

func TestFind(t *testing.T) {
	const cwd = "/home/me/shop"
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
		{"bash -lc 'cd api && docker compose up'", cwd + "/api: docker compose up"},
		{`bash -c "docker compose exec db psql -c \"select 1\""`, cwd + `: docker compose exec db psql -c select 1`},
		{"docker compose -f infra/compose.yml up", cwd + "/infra: docker compose -f infra/compose.yml up"},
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
