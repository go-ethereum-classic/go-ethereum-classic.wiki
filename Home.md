# Go Ethereum Classic — Fork Documentation

The full documentation is available at **[GitHub Pages](https://go-ethereum-classic.github.io/go-ethereum-classic/)**.

## Available versions

- [v1.17.12](https://go-ethereum-classic.github.io/go-ethereum-classic/1.17.12/)
- [v1.17.11](https://go-ethereum-classic.github.io/go-ethereum-classic/1.17.11/)
- [v1.17.4](https://go-ethereum-classic.github.io/go-ethereum-classic/1.17.4/)
- [v1.17.3](https://go-ethereum-classic.github.io/go-ethereum-classic/1.17.3/)
- [v1.16.8](https://go-ethereum-classic.github.io/go-ethereum-classic/1.16.8/)

## Development

To regenerate the documentation locally:

```bash
# Generate wiki format (flat markdown).
#
# NOTE: the default --out-dir is this wiki repo's root, which would overwrite this
# hand-maintained Home.md. Always pass an explicit --out-dir when testing locally.
go run generate.go --repo-root=../go-ethereum-classic --core-geth-root=../core-geth \
    --data-dir=v1.17.12 --format=wiki --out-dir=/tmp/wiki-smoke

# Generate mkdocs format (for GitHub Pages)
go run generate.go --repo-root=../go-ethereum-classic --core-geth-root=../core-geth \
    --data-dir=v1.17.12 --format=mkdocs --out-dir=/tmp/site

# Preview locally
mike serve -F /tmp/site/mkdocs.yml
```
