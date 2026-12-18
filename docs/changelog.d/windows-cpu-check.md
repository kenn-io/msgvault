### Bug fixes

- On Windows AMD64, msgvault now prints which required CPU features are missing (AVX, AVX2, FMA, BMI1, BMI2, LZCNT, MOVBE) and exits, instead of crashing silently with an illegal-instruction error before any output on older CPUs.
