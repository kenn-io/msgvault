### Bug fixes

- Merging two accounts now ends agent tokens that would gain the merged messages,
  and `merge-account` names them. Before, a token for one account could read the
  whole history of the other after the merge.
