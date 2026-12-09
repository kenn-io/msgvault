### Bug fixes

- Full analytics cache rebuilds no longer discard the entire build when the conversation policy revision advances mid-build. Instead, the builder reconciles only the policy-dependent datasets in staging against the new revision before publishing, and logs both expected and live revisions if publication is rejected.
