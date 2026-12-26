### Bug fixes

- Visual search in a SQLite archive with more than 4,096 indexed images no longer fails with `k value in knn query too large` when a filter matches few images, or when you load later pages.
- Visual search in a SQLite archive no longer skips images on later pages when many images score the same, such as copies of one picture in several messages.
