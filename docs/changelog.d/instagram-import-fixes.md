### Bug fixes

- Instagram imports now isolate unaccepted `message_requests` senders per thread so strangers sharing a friend's display name stay separate, keep saved conversation profiles intact across later imports (including when a request is accepted or an older request export is replayed), and save and refresh the account owner's auto-confirmed default identity so received messages count as contact without attributing another person's messages to the owner after a profile rename.
