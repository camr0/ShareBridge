# Recipient access rules

Proposed behavior for ShareBridge links. Owners choose a default once so they can keep using **Share** in Immich without configuring each link.

## Who can open a link?

Every mode requires an active link. The table describes the additional checks ShareBridge would make.

| Mode | Who gets in | What happens if a recipient forwards the link? |
| --- | --- | --- |
| Anyone with the link | Anyone who has the link | The next person can open it immediately. |
| Shared password | Anyone who also knows the agent's shared password | The next person needs the password too. |
| Approved accounts | Anyone signed in with a verified Google, GitHub, or ShareBridge account | The next person can sign in with their own account. |
| Owner approval | A signed-in recipient with a verified email address the owner invited | The next person must also be on the invite list. |

**Approved accounts** means any verified account. Sign-in identifies the visitor. Automated clients can also have accounts. Show "Anyone signed in" under this option in setup.

**Owner approval** adds an email check to the same sign-in flow. The owner can invite any email address in advance. They do not have to approve each visit. For example, an invitation to Lee's work address works with any supported account that verifies that address. Lee's personal Gmail account alone would not qualify.

## Setup and existing shares

- Ask new owners to choose a mode during setup. Explain what a forwarded link reveals before they confirm.
- Preserve existing installations on upgrade. Show the current mode and offer to protect existing shares when the owner changes the default.
- Apply the default to new shares, including those the agent discovers automatically. Show the effective policy on each share.
- For Owner approval, start with the agent's saved recipients. Let the owner edit the list for an individual share. An empty list grants no recipient access.
- Keep any Immich password, expiration, and revocation in force. If both layers require passwords, explain which one each prompt expects. Never copy the agent password into a link.

## Delivery order and acceptance tests

1. **Link and shared password.** Create a quick share without an Immich password. Confirm the agent policy alone determines whether the recipient sees a prompt. Test a separate Immich password too. Let owners rotate the shared password and invalidate remembered access. Limit repeated guesses.
2. **Approved accounts.** Offer Google, GitHub, and ShareBridge sign-in. Require a verified email. If the provider supplies none, offer email verification. Test a signed-out visitor, an unverified address, and two unrelated verified accounts. Both verified accounts should get in.
3. **Owner approval.** Reuse sign-in and match a verified address against the current invite list. Test a forwarded link, a removed recipient, and an empty list. A typed address alone never proves ownership.
4. **Immich integration.** Check whether Immich exposes the intended recipients, their verified addresses, and membership changes. Test removal and loss of sync before enabling imports. Keep manual invitations available. Never interpret missing data as permission to open a share.

Check access before returning filenames, album details, thumbnails, previews, or downloads. Enforce the same decision on direct and relay connections. Test reconnects, transport switches, and revocation during a transfer. Stop further transfers when access ends. Files already saved by recipients remain on their devices.

## Decisions before implementation

- Should an owner be able to relax the agent default on one share? Start with stricter overrides only.
- Should a remembered password apply to one share or all shares on the agent? Start with one share and an explicit expiration.
- How should a change to the agent's recipient list affect shares with custom lists? Show the affected shares before the owner confirms a change.
