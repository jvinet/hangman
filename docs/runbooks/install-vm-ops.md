# Install hangman in vm-ops

Goal: run `hangman serve` in vm-ops, with approved commands running as a
separate `ops` account that holds the cloud credentials.

⚠ These steps have not yet been run end to end. The broker, the TUI and the
sandbox are tested with `run_as = ""` (commands as the broker's own account);
the `sudo -u ops` path is not. Step 9 is the check for it.

1. **Create the `ops` account**, which approved commands run as. It owns the
   AWS and kube configs and the SSO login, and can't write hangman's files:

   ```sh
   sudo useradd --create-home --shell /bin/bash ops
   ```

2. **Let ops's systemd user manager run without a login session.** Every
   command runs as a transient unit in it:

   ```sh
   sudo loginctl enable-linger ops
   ```

3. **Install the binary, owned by root**, so that neither account can replace
   it. The sudoers rule names this path:

   ```sh
   make build
   sudo install -o root -g root -m 0755 dist/hangman /usr/local/bin/hangman
   ```

4. **Allow the operator's account to run the helper as ops**, and nothing
   else. Replace `OPERATOR` in `deploy/hangman.sudoers` with the account that
   will run `hangman serve`, then:

   ```sh
   sudo visudo -cf deploy/hangman.sudoers
   sudo install -o root -g root -m 0440 deploy/hangman.sudoers /etc/sudoers.d/hangman
   ```

5. **Install the tools system-wide.** A request's `PATH` holds only root-owned
   directories (`/usr/local/sbin:/usr/local/bin:/usr/bin` by default), so a
   tool in someone's `~/.local/bin` is not found. kubectl, the AWS CLI, psql
   and jq are the likely set.

6. **Set up ops's credentials.** As ops (`sudo -iu ops`), write
   `~/.aws/config` with the SSO profiles and **no default profile**, and
   `~/.kube/config` with **no current-context**, so that a command that names
   no target fails instead of using a default.

   Commands use the AWS CLI's own SSO, not Granted's `assume` (see
   docs/design/hangman.md). Give the profiles an `[sso-session]` section, so
   that the AWS CLI refreshes its token itself, and set `AWS_PROFILE` in each
   kube user's `exec` block. vm-ops has no browser, so log in with a device
   code and open the link it prints on any machine:

   ```sh
   aws sso login --sso-session <name> --use-device-code --no-browser
   ```

   When the session ends, AWS commands fail until you log in again.

7. **Write the broker's config** in the operator's account:

   ```sh
   mkdir -p ~/.config/hangman
   cp deploy/serve.example.toml ~/.config/hangman/serve.toml
   ```

   Set `listen` to the vm-ops tailnet address, `allow` to vm-dev's tailnet
   IP, and `execution.writable_paths` to the caches the tools write (the AWS
   SSO token cache at least). Every other path is read-only to a command.

8. **Close the other routes in.** In the tailnet policy, allow vm-dev to reach
   vm-ops on the hangman port only. Firewall vm-ops' other interfaces, so that
   vm-dev can't reach its sshd over a shared hypervisor network.

9. **Check the sudo path.** This should fail with `hangman helper: reading the
   job: EOF`, which proves sudo ran the helper as ops without a password:

   ```sh
   sudo -n -u ops /usr/local/bin/hangman helper </dev/null
   ```

   Then start the broker. The header's `Tools:` line should read `built HH:MM`.
   Building the manifest runs a probe unit as ops, which is the first real
   test of `systemd-run --user` from under sudo. `:tools` lists any probe
   that failed:

   ```sh
   hangman serve
   ```

10. **Run a request from vm-dev** and approve it in the TUI. It should print
    `ops`:

    ```sh
    hangman tools
    hangman run -d "smoke test: which account runs commands" -- id -un
    ```

    Then run each tool you rely on once, such as
    `aws --profile <Account>/<Role> sts get-caller-identity`. A command can't
    open a Unix socket, so a tool that needs one (a D-Bus keyring, an agent)
    fails in a unit.

11. **Optional: turn on AI vetting.** A model then reads each request before
    you decide on it (see the README's *The AI vetter*). Pick one backend.

    ⚠ Not yet run end to end in vm-ops: the claude backend is tested as the
    broker's own account (`run_as = ""`), and the openai backend only against
    a fake endpoint.

    **Claude Code, on a Claude subscription.** Claude Code reads
    attacker-written text, so it runs as an account of its own: one with no
    cloud credentials, that can't write hangman's files or use hangman's sudo
    rule. As your own account, a hijacked harness could run the helper as ops.

    ```sh
    sudo useradd --create-home --shell /bin/bash hangman-vetter
    sudo -iu hangman-vetter   # then, as hangman-vetter:
    #   install Claude Code with its native installer (~/.local/bin/claude),
    #   run claude, log in with /login (it prints a link to open on any
    #   machine), and quit
    ```

    Uncomment the hangman-vetter line in `deploy/hangman.sudoers`, with
    `OPERATOR` replaced, and install it again as in step 4. Then check that
    sudo runs it without a password, and that its login works:

    ```sh
    sudo -n -H -u hangman-vetter -- /home/hangman-vetter/.local/bin/claude --version
    echo 'Say hi.' | sudo -n -H -u hangman-vetter -- \
      /home/hangman-vetter/.local/bin/claude -p --tools "" --model haiku
    ```

    In serve.toml, set `[vetting] backend = "claude"`, and in
    `[vetting.claude]`, `program` to that path and `run_as = "hangman-vetter"`.

    **An OpenAI-compatible endpoint**, such as OpenCode Zen's. Put the API key
    alone in a file that only your account can read; hangman refuses to start
    when another account can, since approved commands run as one:

    ```sh
    install -m 600 /dev/null ~/.config/hangman/vetter.key
    $EDITOR ~/.config/hangman/vetter.key
    ```

    In serve.toml, set `[vetting] backend = "openai"`, and `[vetting.openai]`'s
    `url`, `model` and `api_key_file`. Each request's payload goes to that
    endpoint: check the model's data retention terms (some of Zen's free
    models keep what they are sent). If the endpoint rejects
    `response_format`, set it to `none`; hangman checks every answer itself.

    Restart `hangman serve`. The header's `Vetter:` line names the backend.
    Send a request, and its review shows `AI VETTER — … reading the payload`
    until the report arrives.
