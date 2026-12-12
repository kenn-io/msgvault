### Improvements

- The built-in search-by-meaning server now uses Arctic XS, which uses far less CPU to index than Nomic: in a 400-message test without a GPU, a full index took 1.5 times less time than before and 26 times less CPU. A setup that uses the built-in Nomic model shows "A smaller built-in model is ready" in Settings, and one click on **Switch** downloads the new model and rebuilds the index in the background while keyword search keeps answering. When a built-in index never finished, Settings shows **Build index** or **Retry** and the click resumes it.
