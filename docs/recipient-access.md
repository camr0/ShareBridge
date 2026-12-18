# Recipient access rules

## Set a global access password

In the agent dashboard, open **Settings** and turn on **Global access password** under **Share access**. Enter at least 8 characters and choose **Set password**. Links do not ask for the password until you set it. A unique passphrase of several words is safer, for the reason given under [How password verification works](#how-password-verification-works). Send the password separately from the link. Use a trusted connection to the agent dashboard and restrict who can change its settings.

New connections to existing and future links require the password, including Immich quick shares. Recipients see it as the **ShareBridge password**. It is separate from a password set on an individual share, for example in Immich. If a share has its own password, recipients need both. Rotating the password affects the next connection. It does not end open transfers. Standalone CLI shares read the setting at startup.

Choose **Change password** to replace it. Turn off the switch and confirm to remove it from all links. Passwords on individual shares still apply. The agent dashboard password is separate.

## Require a verified account

In the agent dashboard, open **Settings** and turn on **Verified accounts** under **Share access**. The switch saves immediately. Recipients then sign in with Google, GitHub, or a ShareBridge account with a verified email before any share opens. The setting applies to new connections on existing and future links and does not end open transfers. It can be combined with the global access password. Turning it off asks for confirmation. Standalone CLI shares read the setting at startup.

The signaling server checks the account and tells the agent whether it passed and the recipient's verified email address. The agent refuses connections without that confirmation. The email is as trustworthy as the signaling server: a compromised server could let someone in or name the wrong person. Use the global access password when a share must stay closed even if that server is compromised.

Recipients see a notice that the sender will see their email, on the sign-in page and again when the share opens. The server sends no email address for shares opened while the setting is off.

When Verified accounts is on, the sender's agent stores the recipient's email with views and downloads in local history. It keeps the latest 1,000 entries for up to 30 days unless you change the limits under **Settings** → **History**. Choose **History** → **Clear history** to remove them without resetting share counters. Set a dashboard password to protect file names and email addresses.

Deploy the signaling server before turning the setting on. With an older server, every connection is refused. ShareBridge email accounts need working SMTP on the server to become verified.

## How password verification works

The agent stores a salted PBKDF2-SHA256 key with 600,000 iterations. Treat the agent configuration as a secret. The browser derives the key locally and sends a one-time HMAC proof. The signaling server forwards the proof and limits authentication messages across connections to each agent. This reduces repeated requests. It cannot stop all traffic, and heavy use can delay other recipients.

The signaling service still delivers the browser code. A captured challenge and proof can be used to check password guesses offline. Eight characters is only the minimum. A longer passphrase is worthwhile because each extra word makes those guesses much slower to succeed. The existing Immich password submission still travels through signaling, so use different passwords for the two checks.

Deploy the signaling server and browser together before enabling the setting on an updated agent. Older clients cannot open a share that requires the new proof.

## Who can open a link?

Every mode requires an active link. Owner approval is planned. The table describes the additional checks ShareBridge would make.

| Mode | Who gets in | What happens if a recipient forwards the link? |
| --- | --- | --- |
| Anyone with the link | Anyone who has the link | The next person can open it immediately. |
| Global access password | Anyone who also knows the agent's global access password | The next person needs the password too. |
| Verified accounts | Anyone signed in with a verified Google, GitHub, or ShareBridge account | The next person can sign in with their own account. |
| Owner approval | A signed-in recipient with a verified email address the owner invited | The next person must also be on the invite list. |

**Verified accounts** keeps a link public while stopping anonymous bots. It does not limit which people can open the link, and a determined operator can still automate a real account.

**Owner approval** adds an email check to the same sign-in flow. The owner can invite any email address in advance. They do not have to approve each visit. For example, an invitation to Lee's work address works with any supported account that verifies that address. Lee's personal Gmail account alone would not qualify.

## Proposed setup and existing shares

- Ask new owners to choose a mode during setup. Explain what a forwarded link reveals before they confirm.
- Preserve existing installations on upgrade. Show the current mode and offer to protect existing shares when the owner changes the default.
- Apply the default to new shares, including those the agent discovers automatically. Show the effective policy on each share.
- For Owner approval, start with the agent's saved recipients. Let the owner edit the list for an individual share. An empty list grants no recipient access.
- Keep any Immich password, expiration, and revocation in force. If both layers require passwords, explain which one each prompt expects. Never copy the agent password into a link.

## Delivery order and acceptance tests

1. **Link and global access password.** The agent-wide setting is available. Remembered access is future work. Create a quick share without an Immich password. Confirm the agent policy alone determines whether the recipient sees a prompt. Test a separate Immich password too. Let owners rotate the global access password and invalidate remembered access. Limit repeated guesses.
2. **Verified accounts.** The agent-wide setting is available. Offer Google, GitHub, and ShareBridge sign-in. Require a verified email. If the provider supplies none, offer email verification. Test a signed-out visitor, an unverified address, and two unrelated verified accounts. Both verified accounts should get in.
3. **Owner approval.** Reuse sign-in and match a verified address against the current invite list. Test a forwarded link, a removed recipient, and an empty list. A typed address alone never proves ownership.
4. **Immich integration.** Check whether Immich exposes the intended recipients, their verified addresses, and membership changes. Test removal and loss of sync before enabling imports. Keep manual invitations available. Never interpret missing data as permission to open a share.

Check access before returning filenames, album details, thumbnails, previews, or downloads. Enforce the same decision on direct and relay connections. Test reconnects, transport switches, and revocation during a transfer. Stop further transfers when access ends. Files already saved by recipients remain on their devices.

## Decisions before implementation

- Should an owner be able to relax the agent default on one share? Start with stricter overrides only.
- Should a remembered password apply to one share or all shares on the agent? Start with one share and an explicit expiration.
- How should a change to the agent's recipient list affect shares with custom lists? Show the affected shares before the owner confirms a change.
