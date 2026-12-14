package repos

import (
	"strings"
	"testing"
)

func TestGithubRepo(t *testing.T) {
	cases := []struct {
		remote string
		// want is the slug; empty means the remote is not a GitHub repository.
		want string
	}{
		{"git@github.com:acme/widgets.git", "acme/widgets"},
		{"git@github.com:acme/widgets", "acme/widgets"},
		{"github.com:acme/widgets.git", "acme/widgets"},
		{"git@GitHub.COM:Acme/Widgets.git", "acme/widgets"},
		{"ssh://git@github.com/acme/widgets.git", "acme/widgets"},
		{"ssh://git@github.com:22/acme/widgets", "acme/widgets"},
		{"ssh://git@ssh.github.com:443/acme/widgets.git", "acme/widgets"},
		{"git@acme.github.com:acme/gadgets.git", "acme/gadgets"},
		{"ssh://git@acme.github.com/acme/gadgets", "acme/gadgets"},
		{"https://github.com/acme/widgets.git", "acme/widgets"},
		{"https://github.com/acme/widgets", "acme/widgets"},
		{"https://github.com/acme/widgets/", "acme/widgets"},
		{"https://github.com/acme/widgets.git/", "acme/widgets"},
		{"HTTPS://GITHUB.COM/Acme/Widgets", "acme/widgets"},
		{"http://github.com/acme/widgets", "acme/widgets"},
		{"git://github.com/acme/widgets.git", "acme/widgets"},
		{"https://user@github.com/acme/widgets", "acme/widgets"},
		{"https://user:token@github.com/acme/widgets.git", "acme/widgets"},
		{"https://www.github.com/acme/widgets", "acme/widgets"},
		{"git@github.com:acme/.github.git", "acme/.github"},
		{"git@github.com:acme/my_repo.v2.git", "acme/my_repo.v2"},
		{"git@github.com:acme-/widgets.git", "acme-/widgets"},
		{"git@github.com:a/b.git", "a/b"},
		{"git@github.com:" + strings.Repeat("a", 39) + "/n.git", strings.Repeat("a", 39) + "/n"},
		{"https://github.com/o/" + strings.Repeat("n", 100), "o/" + strings.Repeat("n", 100)},

		{"", ""},
		{"https://gist.github.com/acme/widgets", ""},
		{"https://work.github.com/acme/widgets", ""},
		{"https://github.com:443/acme/widgets", ""},
		{"https://github.com.evil.com/acme/widgets", ""},
		{"git@github.com.evil.com:acme/widgets", ""},
		{"https://evil.com/github.com/acme/widgets", ""},
		{"evil.com/github.com/acme/widgets", ""},
		{"git@a.b.github.com:acme/widgets", ""},
		{"git@.github.com:acme/widgets", ""},
		{"git@github-work:acme/widgets.git", ""},
		{"git@gitlab.com:acme/widgets.git", ""},
		{"https://gitlab.com/acme/widgets", ""},
		{"https://github.com/acme", ""},
		{"git@github.com:acme", ""},
		{"https://github.com/acme/widgets/tree/main", ""},
		{"https://github.com/acme/widgets?x=1", ""},
		{"https://github.com/acme/widgets#main", ""},
		{"https://github.com/-acme/widgets", ""},
		{"https://github.com/acme/..", ""},
		{"https://github.com/acme/.", ""},
		{"git@github.com:ac_me/widgets.git", ""},
		{"git@github.com:ac.me/widgets.git", ""},
		{"git@github.com:" + strings.Repeat("a", 40) + "/n.git", ""},
		{"https://github.com/o/" + strings.Repeat("n", 101), ""},
		{"git@github.com:acme//widgets.git", ""},
		{"https://github.com/acmé/widgets", ""},
		{"https://github.com/acme/wid%20gets", ""},
		{"https://github.com//widgets", ""},
		{"git@github.com:acme/.git", ""},
		{"/home/me/widgets", ""},
		{"./widgets", ""},
		{"../acme/widgets", ""},
		{"file:///home/me/github.com/acme/widgets", ""},
		{"ext::ssh github.com acme/widgets", ""},
		{`C:\work\widgets`, ""},
		{"ftp://github.com/acme/widgets", ""},
	}
	for _, tc := range cases {
		got, ok := githubRepo(tc.remote)
		if got != tc.want || ok != (tc.want != "") {
			t.Errorf("githubRepo(%q) = %q, %t; want %q", tc.remote, got, ok, tc.want)
		}
	}
}
