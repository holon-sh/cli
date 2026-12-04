------------------------------ MODULE Credentials ------------------------------
\* Several holon processes sharing one credential file, as pkg/installation/auth.go
\* and credentials.go keep it. Every action names the code it stands for. A step
\* here is one file read, one atomic rename, or one identity provider request.
\* A pass assumes: the flock excludes every other process; a rename replaces the
\* file in one step; no process dies between the provider's answer to a renewal and
\* the rename that saves it (then the file keeps a spent token and
\* StoredTokensAreLive fails; the code cannot make those one step); the provider
\* always rotates on renewal and never expires tokens by age. Not covered:
\* goroutines sharing one Client (mu), lock wait times, service-account tokens,
\* file permissions, a file for another installation or issuer, the device flow.
EXTENDS Naturals

CONSTANTS
    Procs,      \* holon processes that share one credential file
    MaxLogins,  \* a sign-in may begin until this many have completed
    MaxTokens,  \* refresh tokens the identity provider may issue
    Fault       \* "none", or one deliberate break of the code (see faults/)

VARIABLES
    file,         \* the credential file: authState's version and refresh token, None when absent
    live,         \* refresh tokens the identity provider still accepts
    lock,         \* holder of the flock on the file, or "free"
    mem,          \* each process's Client.state
    pc,           \* where each process is
    before,       \* loginInteractive's before.Version
    minted,       \* a device-flow token a process holds and has not saved
    nextVersion, nextToken,
    \* What the rules below are written against. The code has no such fields.
    identity,     \* the sign-in a process first loaded, or made itself
    served,       \* the sign-in whose token a process last handed to a caller
    started,      \* the sign-in on disk when a process began holon login
    spent,        \* a process presented a refresh token that was already spent
    stale         \* a sign-in replaced credentials saved after it began

vars == <<file, live, lock, mem, pc, before, minted, nextVersion, nextToken,
          identity, served, started, spent, stale>>

None == 0
Empty == [version |-> None, refresh |-> None]

Init ==
    /\ file = Empty
    /\ live = {}
    /\ lock = "free"
    /\ mem = [p \in Procs |-> Empty]
    /\ pc = [p \in Procs |-> "idle"]
    /\ before = [p \in Procs |-> None]
    /\ minted = [p \in Procs |-> None]
    /\ nextVersion = 1
    /\ nextToken = 1
    /\ identity = [p \in Procs |-> None]
    /\ served = [p \in Procs |-> None]
    /\ started = [p \in Procs |-> None]
    /\ spent = FALSE
    /\ stale = FALSE

Go(p, to) == pc' = [pc EXCEPT ![p] = to]

\* loadCredentials refuses a file another sign-in wrote (errCredentialChanged).
\* code: installation.Client.loadCredentials installation.errCredentialChanged
Mismatch(p) ==
    /\ Fault # "no_version_check"
    /\ mem[p].version # None
    /\ mem[p].version # file.version

\* loadCredentials succeeds: the file exists and is this process's sign-in.
Loadable(p) == file.version # None /\ ~Mismatch(p)

\* code: installation.Client.readState installation.readCredentialFile
Load(p) ==
    /\ mem' = [mem EXCEPT ![p] = file]
    /\ identity' = [identity EXCEPT ![p] = IF mem[p].version = None THEN file.version ELSE @]

----------------------------------------------------------------------------
\* resourceToken: withLock around token (auth.go).

\* withLock takes the flock for token, for any resource: one refresh token serves them all.
\* code: installation.Client.withLock installation.Client.resourceToken
TokenLock(p) ==
    /\ pc[p] = "idle"
    /\ IF Fault = "renew_unlocked" THEN UNCHANGED lock ELSE lock = "free" /\ lock' = p
    /\ Go(p, "token_load")
    /\ UNCHANGED <<file, live, mem, before, minted, nextVersion, nextToken,
                   identity, served, started, spent, stale>>

\* token calls loadCredentials.
\* code: installation.Client.token
TokenLoad(p) ==
    /\ pc[p] = "token_load"
    /\ IF ~Loadable(p)
         THEN Go(p, "unlock") /\ UNCHANGED <<mem, identity>>
         ELSE Load(p) /\ Go(p, "token_use")
    /\ UNCHANGED <<file, live, lock, before, minted, nextVersion, nextToken,
                   served, started, spent, stale>>

\* token returns the resource's cached access token, which has not expired.
TokenCached(p) ==
    /\ pc[p] = "token_use"
    /\ served' = [served EXCEPT ![p] = mem[p].version]
    /\ Go(p, "unlock")
    /\ UNCHANGED <<file, live, lock, mem, before, minted, nextVersion, nextToken,
                   identity, started, spent, stale>>

\* renewToken presents the refresh token for the resource. The identity provider
\* rotates it, or refuses one it has already rotated or revoked
\* (errReauthenticationRequired).
\* code: installation.Client.renewToken
TokenRenew(p) ==
    /\ pc[p] = "token_use"
    /\ LET old == mem[p].refresh IN
         IF old \in live
           THEN /\ nextToken <= MaxTokens
                /\ live' = (live \ {old}) \cup {nextToken}
                /\ nextToken' = nextToken + 1
                /\ mem' = [mem EXCEPT ![p].refresh = nextToken]
                /\ Go(p, "token_write")
                /\ UNCHANGED spent
           ELSE /\ spent' = TRUE
                /\ Go(p, "unlock")
                /\ UNCHANGED <<live, nextToken, mem>>
    /\ UNCHANGED <<file, lock, before, minted, nextVersion, identity, served,
                   started, stale>>

\* token saves the whole state with writeState, an atomic rename.
\* code: installation.Client.writeState installation.writeAtomicFile
TokenWrite(p) ==
    /\ pc[p] = "token_write"
    /\ file' = mem[p]
    /\ served' = [served EXCEPT ![p] = mem[p].version]
    /\ Go(p, "unlock")
    /\ UNCHANGED <<live, lock, mem, before, minted, nextVersion, nextToken,
                   identity, started, spent, stale>>

----------------------------------------------------------------------------
\* loginInteractive (holon login, or the sign-in a signed-out command starts).

\* before, _ := m.readState(), without the lock.
\* code: installation.Client.loginInteractive
LoginBefore(p) ==
    /\ pc[p] = "idle"
    /\ nextVersion <= MaxLogins
    /\ before' = [before EXCEPT ![p] = file.version]
    /\ started' = [started EXCEPT ![p] = file.version]
    /\ Go(p, "login_device")
    /\ UNCHANGED <<file, live, lock, mem, minted, nextVersion, nextToken,
                   identity, served, spent, stale>>

\* deviceToken, naming no resource.
LoginDevice(p) ==
    /\ pc[p] = "login_device"
    /\ nextToken <= MaxTokens
    /\ live' = live \cup {nextToken}
    /\ minted' = [minted EXCEPT ![p] = nextToken]
    /\ nextToken' = nextToken + 1
    /\ Go(p, "login_lock")
    /\ UNCHANGED <<file, lock, mem, before, nextVersion, identity, served,
                   started, spent, stale>>

LoginLock(p) ==
    /\ pc[p] = "login_lock"
    /\ lock = "free"
    /\ lock' = p
    /\ Go(p, "login_check")
    /\ UNCHANGED <<file, live, mem, before, minted, nextVersion, nextToken,
                   identity, served, started, spent, stale>>

\* saved.Version != before.Version is errCredentialChanged.
LoginCheck(p) ==
    /\ pc[p] = "login_check"
    /\ IF Fault # "no_login_check" /\ file.version # before[p]
         THEN Go(p, "unlock")
         ELSE Go(p, "login_write")
    /\ UNCHANGED <<file, live, lock, mem, before, minted, nextVersion, nextToken,
                   identity, served, started, spent, stale>>

\* writeState(state) with a new Version and the new refresh token; m.state = state.
LoginWrite(p) ==
    /\ pc[p] = "login_write"
    /\ LET new == [version |-> nextVersion, refresh |-> minted[p]] IN
         /\ file' = new
         /\ mem' = [mem EXCEPT ![p] = new]
    /\ stale' = (stale \/ (file.version # None /\ file.version # started[p]))
    /\ identity' = [identity EXCEPT ![p] = nextVersion]
    /\ served' = [served EXCEPT ![p] = None]
    /\ nextVersion' = nextVersion + 1
    /\ Go(p, "unlock")
    /\ UNCHANGED <<live, lock, before, minted, nextToken, started, spent>>

----------------------------------------------------------------------------
\* logout: withLock around revokeRefreshTokens and removeCredentialFile.

\* code: installation.Client.logout
LogoutLock(p) ==
    /\ pc[p] = "idle"
    /\ lock = "free"
    /\ lock' = p
    /\ Go(p, "logout_revoke")
    /\ UNCHANGED <<file, live, mem, before, minted, nextVersion, nextToken,
                   identity, served, started, spent, stale>>

\* revokeRefreshTokens revokes the refresh token in the file, or fails.
\* code: installation.Client.revokeRefreshTokens
LogoutRevoke(p) ==
    /\ pc[p] = "logout_revoke"
    /\ live' \in {live, live \ {file.refresh}}
    /\ Go(p, "logout_remove")
    /\ UNCHANGED <<file, lock, mem, before, minted, nextVersion, nextToken,
                   identity, served, started, spent, stale>>

\* removeCredentialFile.
\* code: installation.removeCredentialFile
LogoutRemove(p) ==
    /\ pc[p] = "logout_remove"
    /\ file' = Empty
    /\ Go(p, "unlock")
    /\ UNCHANGED <<live, lock, mem, before, minted, nextVersion, nextToken,
                   identity, served, started, spent, stale>>

----------------------------------------------------------------------------

\* withLock's deferred Unlock, and the return to the caller.
Unlock(p) ==
    /\ pc[p] = "unlock"
    /\ lock' = IF lock = p THEN "free" ELSE lock
    /\ Go(p, "idle")
    /\ before' = [before EXCEPT ![p] = None]
    /\ minted' = [minted EXCEPT ![p] = None]
    /\ started' = [started EXCEPT ![p] = None]
    /\ UNCHANGED <<file, live, mem, nextVersion, nextToken, identity, served, spent, stale>>

\* The process exits and a new holon starts: NewClient with an empty state.
\* code: installation.NewClient installation.Client.state
Restart(p) ==
    /\ pc[p] = "idle"
    /\ mem[p] # Empty \/ identity[p] # None \/ served[p] # None
    /\ mem' = [mem EXCEPT ![p] = Empty]
    /\ identity' = [identity EXCEPT ![p] = None]
    /\ served' = [served EXCEPT ![p] = None]
    /\ UNCHANGED <<file, live, lock, pc, before, minted, nextVersion, nextToken,
                   started, spent, stale>>

\* The identity provider's budget of tokens is spent: the end of a bounded run.
Exhausted == nextToken > MaxTokens /\ UNCHANGED vars

Next ==
    \/ Exhausted
    \/ \E p \in Procs :
            \/ TokenLock(p)
            \/ TokenLoad(p)
            \/ TokenCached(p)
            \/ TokenRenew(p)
            \/ TokenWrite(p)
            \/ LoginBefore(p)
            \/ LoginDevice(p)
            \/ LoginLock(p)
            \/ LoginCheck(p)
            \/ LoginWrite(p)
            \/ LogoutLock(p)
            \/ LogoutRevoke(p)
            \/ LogoutRemove(p)
            \/ Unlock(p)
            \/ Restart(p)

Spec == Init /\ [][Next]_vars

----------------------------------------------------------------------------
\* The rules.

\* No process presents a refresh token the identity provider no longer accepts.
RefreshTokenSpentOnce == ~spent

\* Whenever no process holds the lock, the refresh token in the file is one the
\* identity provider still accepts.
StoredTokensAreLive ==
    lock = "free" => (file.refresh # None => file.refresh \in live)

\* A process hands its callers tokens of one sign-in only: the one it first
\* loaded, or the one it made itself.
OneIdentityPerProcess ==
    \A p \in Procs : served[p] # None => served[p] = identity[p]

\* A sign-in never replaces credentials that were saved after it began.
NewestSignInWins == ~stale

=============================================================================
