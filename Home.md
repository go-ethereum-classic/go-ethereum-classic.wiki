# Go Ethereum Classic — Fork Documentation

The full documentation is available at **[GitHub Pages](https://diega.github.io/go-ethereum-classic/)**.

## Available versions

## Development

To regenerate the documentation locally:

```bash
# Generate wiki format (flat markdown)
go run generate.go --repo-root=../go-ethereum --core-geth-root=../core-geth

# Generate mkdocs format (for GitHub Pages)
go run generate.go --repo-root=../go-ethereum --core-geth-root=../core-geth \
    --format=mkdocs --out-dir=/tmp/site

# Preview locally
mike serve -F /tmp/site/mkdocs.yml
```
