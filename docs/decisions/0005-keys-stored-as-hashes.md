# 0005. Team keys are stored as SHA-256 hashes

## Decision

The configuration file holds the SHA-256 of each team key, never the key. `llm-gateway keygen` creates a key (24 random bytes from `crypto/rand`, prefixed `lgw-`) and prints it once together with the hash. At request time the gateway hashes the presented key and looks the hash up.

## Why

- The configuration file can be committed, shared and read by operators without handing out working credentials.
- The keys are random and long, so there is nothing to brute-force or to look up in a table of common passwords. A fast hash is enough, and a slow password hash would only add cost to every request.
- Looking up a hash in a map means the comparison never touches the presented key, and a guess learns nothing from how long the lookup takes.

## Costs

- A lost key cannot be shown again. A new one is made and the old line is removed.
- Keys are read at start-up. Changing them means restarting the gateway. Reloading and a key store with expiry are later work.

## Alternatives

- Plain keys in the file: simplest, and the most dangerous thing to commit by accident.
- A password hash such as bcrypt: protects low-entropy secrets, which these are not.
