### Bug fixes

- Request only inline images when a Teams message links to Microsoft Graph. A link in the text of a message could make the import request other Graph pages with your sign-in and store the answer as an attachment. A link that is not an image no longer keeps the other images of the message from being stored.
