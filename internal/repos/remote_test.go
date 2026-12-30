package repos

import (
	"strings"
	"testing"
)

func TestRepoKey(t *testing.T) {
	deep := strings.Repeat("g/", maxPathSegments-1) + "p"
	cases := []struct {
		remote string
		// want is the key; empty means the remote is not recorded.
		want string
	}{
		{"git@github.com:acme/widgets.git", "github.com/acme/widgets"},
		{"git@github.com:acme/widgets", "github.com/acme/widgets"},
		{"github.com:acme/widgets.git", "github.com/acme/widgets"},
		{"git@GitHub.COM:Acme/Widgets.git", "github.com/acme/widgets"},
		{"ssh://git@github.com/acme/widgets.git", "github.com/acme/widgets"},
		{"ssh://git@github.com:22/acme/widgets", "github.com/acme/widgets"},
		{"git+ssh://git@github.com/acme/widgets.git", "github.com/acme/widgets"},
		{"ssh+git://git@github.com/acme/widgets.git", "github.com/acme/widgets"},
		{"ssh://git@ssh.github.com:443/acme/widgets.git", "github.com/acme/widgets"},
		{"git@acme.github.com:acme/gadgets.git", "github.com/acme/gadgets"},
		{"ssh://git@acme.github.com/acme/gadgets", "github.com/acme/gadgets"},
		{"https://github.com/acme/widgets.git", "github.com/acme/widgets"},
		{"https://github.com/acme/widgets", "github.com/acme/widgets"},
		{"https://github.com/acme/widgets/", "github.com/acme/widgets"},
		{"https://github.com/acme/widgets.git/", "github.com/acme/widgets"},
		{"https://GITHUB.COM/Acme/Widgets", "github.com/acme/widgets"},
		{"http://github.com/acme/widgets", "github.com/acme/widgets"},
		{"git://github.com/acme/widgets.git", "github.com/acme/widgets"},
		{"https://user@github.com/acme/widgets", "github.com/acme/widgets"},
		{"https://user:token@github.com/acme/widgets.git", "github.com/acme/widgets"},
		{"https://alice%40example.com@git.example.com/team/widgets.git", "git.example.com/team/widgets"},
		{"https://alice:p%40ss%2Fw0rd@git.example.com/team/widgets.git", "git.example.com/team/widgets"},
		{"https://github.com:443/acme/widgets", "github.com/acme/widgets"},
		{"https://www.github.com/acme/widgets", "github.com/acme/widgets"},
		{"git@www.github.com:acme/widgets.git", "github.com/acme/widgets"},
		{"git@github.com:acme/.github.git", "github.com/acme/.github"},
		{"git@github.com:acme/my_repo.v2.git", "github.com/acme/my_repo.v2"},
		{"git@github.com:a/b.git", "github.com/a/b"},
		// Other hosts are recorded as their URLs name them.
		{"git@gitlab.com:group/sub/project.git", "gitlab.com/group/sub/project"},
		{"https://gitlab.com/Group/Sub/Project.git", "gitlab.com/group/sub/project"},
		{"ssh://git@git.example.com:2222/team/tools/widgets.git", "git.example.com/team/tools/widgets"},
		{"https://ghe.example.com:8443/acme/widgets", "ghe.example.com/acme/widgets"},
		{"git@bitbucket.org:acme/widgets.git", "bitbucket.org/acme/widgets"},
		{"git@git.example.com:/srv/git/widgets.git", "git.example.com/srv/git/widgets"},
		{"git@git.example.com:widgets.git", "git.example.com/widgets"},
		{"git@10.0.0.5:acme/widgets.git", "10.0.0.5/acme/widgets"},
		// Over HTTPS, names under github.com are other services.
		{"https://gist.github.com/acme/widgets", "gist.github.com/acme/widgets"},
		{"git@gist.github.com:0123abcd.git", "gist.github.com/0123abcd"},
		// Git strips only a lowercase .git, so this names another path.
		{"https://github.com/acme/widgets.GIT", "github.com/acme/widgets.git"},
		// Only one label under github.com is an SSH alias.
		{"git@a.b.github.com:acme/widgets", "a.b.github.com/acme/widgets"},
		{"https://github.com/acme", "github.com/acme"},
		{"git@github.com:ac_me/-widgets.git", "github.com/ac_me/-widgets"},
		{"https://git.example.com/" + deep, "git.example.com/" + deep},
		{"https://git.example.com/" + strings.Repeat("a", maxKeyBytes-len("git.example.com/")), "git.example.com/" + strings.Repeat("a", maxKeyBytes-len("git.example.com/"))},

		{"", ""},
		{"https://git.example.com/" + strings.Repeat("a", maxKeyBytes-len("git.example.com/")+1), ""},
		{"https://git.example.com/" + deep + "/x", ""},
		{"https://" + strings.Repeat("a", 64) + ".com/acme/widgets", ""},
		{"https://-git.example.com/acme/widgets", ""},
		{"https://git-.example.com/acme/widgets", ""},
		{"https://git_lab.example.com/acme/widgets", ""},
		{"https://git..example.com/acme/widgets", ""},
		{"https://[::1]/acme/widgets", ""},
		{"git@[::1]:acme/widgets", ""},
		{"git@github-work:acme/widgets.git", ""},
		{"https://gitlab/acme/widgets", ""},
		{"git@.github.com:acme/widgets", ""},
		{"https://github.com", ""},
		{"https://github.com/", ""},
		{"git@github.com:", ""},
		{"git@github.com:.git", ""},
		{"https://github.com/acme/widgets?x=1", ""},
		{"https://github.com/acme/widgets#main", ""},
		{"https://github.com/acme/..", ""},
		{"https://github.com/acme/.", ""},
		{"https://github.com/acme/../widgets", ""},
		{"git@github.com:acme//widgets.git", ""},
		{"https://github.com//widgets", ""},
		{"git@github.com:acme/.git", ""},
		{"https://github.com/acmé/widgets", ""},
		{"https://github.com/\u212Aacme/widgets", ""},
		{"git@git\u212A.example.com:acme/widgets", ""},
		{"https://github.com/acme/wid%20gets", ""},
		{"https://alice%40example.com@git.example.com/team/wid%20gets.git", ""},
		{"git@git.example.com:team/wid%20gets.git", ""},
		{"https://git%2Eexample.com/team/widgets", ""},
		{"git@git%2Eexample.com:team/widgets", ""},
		// Git sends the path as written, so a decoded path is not the one
		// the server sees.
		{"https://github.com/acme%2Fwidgets", ""},
		{"https://github.com/%61cme/widgets", ""},
		// Git matches schemes case-sensitively and cannot fetch these.
		{"HTTPS://github.com/acme/widgets", ""},
		{"SSH://git@github.com/acme/widgets", ""},
		{"git@github.com:acme/wid gets.git", ""},
		{"git@github.com:acme/wid\ngets.git", ""},
		{"git@github.com:~acme/widgets.git", ""},
		{"/home/me/widgets", ""},
		{"./widgets", ""},
		{"../acme/widgets", ""},
		{"./a:b", ""},
		{"file:///home/me/github.com/acme/widgets", ""},
		{"ext::ssh github.com acme/widgets", ""},
		{`C:\work\widgets`, ""},
		{"C:/work/widgets", ""},
		{"ftp://github.com/acme/widgets", ""},
	}
	for _, tc := range cases {
		got, ok := repoKey(tc.remote)
		if got != tc.want || ok != (tc.want != "") {
			t.Errorf("repoKey(%q) = %q, %t; want %q", tc.remote, got, ok, tc.want)
		}
	}
}
