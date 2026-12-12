# Dev Mate placement reusing the installed dependencies (`devreuse.go`)

- DEVREUSE-SAME — A dev Mate tarball declaring the dependencies last-good's installed package declares is staged as last-good's prefix with the package directory replaced by the tarball's, leaving last-good as it was. Breaks: every dev Mate push runs npm install again (6-16 s on a Mate), or the staged install keeps files of the old package.
- DEVREUSE-OTHER — A dev Mate tarball declaring other dependencies stages nothing from last-good and is left to npm. Breaks: a dev Mate runs against dependencies it does not declare.
