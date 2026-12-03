# Install Bits

| Platform | Command |
| --- | --- |
| macOS, Linux (Homebrew) | `brew install datadog-labs/pack/bits` |
| macOS, Linux | `curl -fsSL https://raw.githubusercontent.com/datadog-labs/bits-cli/HEAD/scripts/install.sh \| sh` |
| Windows (PowerShell) | `irm -MaximumRedirection 0 https://raw.githubusercontent.com/datadog-labs/bits-cli/HEAD/scripts/install.ps1 \| iex` |

The install scripts need no administrator rights. `install.sh` needs `curl`,
`tar`, `sha256sum` or `shasum`, and `flock` on Linux. `install.ps1` needs
PowerShell 5.1 or later in its default FullLanguage mode. Both verify the
archive against the release checksums before making it active.

If `irm` fails with "Could not create SSL/TLS secure channel", enable TLS 1.2
for the session first:

```powershell
[Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
```

You can also extract a [release archive](https://github.com/datadog-labs/bits-cli/releases)
and add its `bin` directory to your PATH, without automatic updates.

## Where it goes

| | macOS, Linux | Windows |
| --- | --- | --- |
| Releases | `~/.local/share/bits/versions/<version>/` | `%LOCALAPPDATA%\bits\versions\<version>\` |
| Active release | `~/.local/share/bits/current` | `%LOCALAPPDATA%\bits\current` |
| `bits` command | `~/.local/bin/bits`, a link to `current/bin/bits` | `%LOCALAPPDATA%\bits\current\bin` on your user `PATH` |

On macOS and Linux, an absolute `XDG_DATA_HOME` replaces `~/.local/share`.
Older releases stay on disk so running sessions keep their matching helpers.

## PATH

On Windows, the installer adds the command directory to your user PATH.
Restart terminals and editors that were already open.

On macOS and Linux, the installer never edits your shell startup files. It
prints what to run when `~/.local/bin` is not on your `PATH`, for example with
zsh:

```sh
echo 'export PATH="$HOME/.local/bin:$PATH"' >> "${ZDOTDIR:-$HOME}/.zshrc"
```

Both installers warn when another `bits`, such as a Homebrew one, comes first.

## Install a specific release

```sh
curl -fsSL https://raw.githubusercontent.com/datadog-labs/bits-cli/HEAD/scripts/install.sh | BITS_VERSION=v0.1.0 sh
```

```powershell
$env:BITS_VERSION = 'v0.1.0'; irm -MaximumRedirection 0 https://raw.githubusercontent.com/datadog-labs/bits-cli/HEAD/scripts/install.ps1 | iex
```

## Updates

When a release is out, Bits offers to update at startup. Run `bits update` to
update at any time. Set `BITS_NO_UPDATE_CHECK=1` to stop the startup check.

A script installation updates by running the current install script on its own
installation root; `XDG_DATA_HOME`, `LOCALAPPDATA`, and `BITS_VERSION` do not
move or pin it. Homebrew installations update with `brew upgrade`, once the
formula has the release.

## Links from Datadog

Registering Bits as the handler for `datadog-bits-cli://` links is off by
default for now. Set `BITS_NO_DEEP_LINKS=0` to opt in. Then, on Linux, after
your first message in an interactive chat, Bits writes
`${XDG_DATA_HOME:-~/.local/share}/applications/datadog-bits-cli-url-handler.desktop`
and makes it the default handler for `datadog-bits-cli://` links with
`xdg-mime`. It does this again only when the path of `bits` or the handler
changes, or when the last attempt failed or found no `xdg-mime`; it reports a
failure once. A `bits` path containing `%` cannot be registered. Prerelease and
development builds do not register. Leaving the variable unset, or any value
other than `0`, turns it off; the [uninstall](#uninstall) steps remove the
handler.

## Verify the installer

The commands run the scripts in
[`scripts/`](https://github.com/datadog-labs/bits-cli/tree/main/scripts) on the
default branch. To read a script before running it:

```sh
curl -fsSLO https://raw.githubusercontent.com/datadog-labs/bits-cli/HEAD/scripts/install.sh && less install.sh && sh install.sh
```

Replacing `HEAD` with a commit pins that run only: `bits update` always runs
the current default-branch script, so installs and updates trust these scripts
as well as the release workflow. To verify that an archive was built by the
release workflow, run `gh attestation verify` on it, as
[RELEASE.md](RELEASE.md) shows.

## Uninstall

```sh
rm ~/.local/bin/bits
rm -rf "${XDG_DATA_HOME:-$HOME/.local/share}/bits"
rm -f "${XDG_DATA_HOME:-$HOME/.local/share}/applications/datadog-bits-cli-url-handler.desktop"
rm -f ~/.bits-cli/deeplink.json ~/.bits-cli/deeplink.json.lock
```

If that `bits` directory is a symlink, also remove its target.

On Windows, delete `%LOCALAPPDATA%\bits`, then search the Start menu for
**Edit environment variables for your account** and remove the Bits entry from
`Path`, along with the `BITS_INSTALL_BIN` variable if the installer created it.

Uninstalling keeps your sign-in and settings.
