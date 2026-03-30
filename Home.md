# Go Ethereum Classic — Fork Documentation

The full documentation is available at **[GitHub Pages](https://go-ethereum-classic.github.io/go-ethereum-classic/)**.

## Available versions

## Development

To regenerate the documentation locally:

```bash
# Generate wiki format (flat markdown).
#
# NOTE: the default --out-dir is this wiki repo's root, which would overwrite this
# hand-maintained Home.md. Always pass an explicit --out-dir when testing locally.
go run generate.go --repo-root=../go-ethereum-classic --core-geth-root=../core-geth \
    --data-dir=v<version> --format=wiki --out-dir=/tmp/wiki-smoke

# Generate mkdocs format (for GitHub Pages)
go run generate.go --repo-root=../go-ethereum-classic --core-geth-root=../core-geth \
    --data-dir=v<version> --format=mkdocs --out-dir=/tmp/site

# Preview locally
mike serve -F /tmp/site/mkdocs.yml
```
