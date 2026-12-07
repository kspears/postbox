<script lang="ts">
  import { currentAccount, type Account } from './api';
  import Shell from './Shell.svelte';
  import SignIn from './SignIn.svelte';

  // undefined while the first check is in flight, so neither screen flashes.
  let account = $state<Account | null | undefined>(undefined);
  let notice = $state<'password_changed' | undefined>(undefined);

  currentAccount().then(
    (found) => (account = found),
    () => (account = null),
  );
</script>

{#if account === null}
  <SignIn
    {notice}
    onSignedIn={(a) => {
      notice = undefined;
      account = a;
    }}
  />
{:else if account}
  <Shell
    {account}
    onSignedOut={(reason) => {
      // A request that left with the cookie from before a password change in this session is
      // refused, though the browser holds the new cookie by now; asking again tells the two
      // apart. Several signals can arrive at once, so a reason given is kept.
      if (reason) notice = reason;
      const signedOut = () => (account = null);
      currentAccount().then((found) => {
        if (found && found.account === account?.account) notice = undefined;
        else signedOut();
      }, signedOut);
    }}
  />
{/if}
