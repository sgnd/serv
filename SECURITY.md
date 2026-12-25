# Security

Serv runs other people's code on every node and keeps the state of apps on a chain. A security bug can let one app or one account stop a node, read what it should not, or change the state of an app it does not own.

## Report a problem

Please do not open a public issue for a security problem. Report it privately:

1. Open the [Security tab](https://github.com/sgnd/serv/security) of this repository.
2. Click **Report a vulnerability**.

Say what you found, how to reproduce it, and what an attacker could do. You get an answer within a week. When it is fixed, the change says a security fix shipped, without the way in.

## What counts

- A module, a program or a request that stops a node, or makes nodes disagree on the state of an app.
- Writing to an app, or deploying its code, without being its owner.
- Reading a private app's data from the log or from a node that should not show it.
- A claim the court accepts that the machine did not compute.

Serv is checked on a local chain only. Do not put anything of value on it yet.
