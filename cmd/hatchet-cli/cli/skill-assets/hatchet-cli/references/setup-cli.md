# Install and Set Up the Hatchet CLI

These are instructions for an AI agent to install the Hatchet CLI and configure a profile. Follow each step in order.

## Step 1: Check if Already Installed

```bash
hatchet --version
```

If this prints a version number, the CLI is already installed. Skip to Step 3 (choose a connection mode).

If the command is not found, proceed to Step 2.

## Step 2: Install the CLI

On macOS, Linux, or WSL:

```bash
curl -fsSL https://install.hatchet.run/install.sh | bash
```

Alternatively, on macOS via Homebrew:

```bash
brew install hatchet-dev/hatchet/hatchet --cask
```

Alternatively, with Node.js (macOS, Linux, and Windows):

```bash
npm i -g @hatchet-dev/cli
```

After installation, verify it worked:

```bash
hatchet --version
```

## Step 3: Choose a Connection Mode

- **Local development (default)**: use embedded mode. It runs a full Hatchet engine inside the worker process with no API token, account, or server. Follow `local-dev-embedded.md` and skip the rest of this document.
- **Hatchet Cloud or a self-hosted instance**: you need a profile backed by an API token. Continue with Step 4.

## Step 4: Check for Existing Profiles

```bash
hatchet profile list
```

If a profile already exists that connects to the correct Hatchet instance, note its name and use it as the `-p` flag in all subsequent commands. You are done.

If no profiles exist or the correct one is missing, proceed to Step 5.

## Step 5: Create a Profile

If the user can approve a request in their browser, log in and let the dashboard create the token. Add `--host <dashboard URL>` for a self-hosted instance:

```bash
hatchet login --name HATCHET_PROFILE
```

The command waits until the user approves the request in the dashboard, then saves the profile. If the browser is on another machine, add `--no-browser` and ask the user to open the printed link and paste the token into the prompt.

Otherwise, you need a Hatchet API token for the target deployment (Hatchet Cloud or the self-hosted instance). Ask the user for one if you do not have it. Then create a profile:

```bash
hatchet profile add --name HATCHET_PROFILE --token <API_TOKEN>
```

Replace `HATCHET_PROFILE` with a descriptive name (e.g. `local`, `staging`, `production`) and `<API_TOKEN>` with the actual token.

To set it as the default profile (so `-p` is optional in future commands):

```bash
hatchet profile set-default --name HATCHET_PROFILE
```

## Step 6: Verify Connectivity

Test that the profile works by listing workflows:

```bash
hatchet runs list -o json -p HATCHET_PROFILE --since 1h --limit 1
```

If this returns a JSON response (even with an empty rows list), the profile is correctly configured and connected.

## Troubleshooting

- **"command not found"** after install: The CLI binary may not be on your PATH. Check `~/.local/bin/hatchet` or re-run the install script.
- **Authentication error**: The API token may be invalid or expired. Ask the user for a new token and run `hatchet profile update`.
- **Connection refused**: The profile points at a server that is not running. Embedded mode needs no server; prefer it for local development (see `local-dev-embedded.md`). Use `hatchet server start` only when the user explicitly wants a full local stack (dashboard, separate services).
