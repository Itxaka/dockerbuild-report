# Dockerbuild Report Action

This GitHub Action generates a Markdown or HTML report from a `.dockerbuild` file and outputs it to a file and the GitHub Actions summary.

## Usage

```yaml
- name: Build Docker image
  uses: docker/build-push-action@v5
  with:
    outputs: type=dockerbuild,dest=build.dockerbuild

- name: Generate report (Markdown summary)
  uses: itxaka/dockerbuild-report-action@v1
  with:
    dockerbuild_file: build.dockerbuild
    output_file: buildkit_report.md
    output_format: md

- name: Generate report (HTML summary)
  uses: itxaka/dockerbuild-report-action@v1
  with:
    dockerbuild_file: build.dockerbuild
    output_file: buildkit_report.html
    output_format: html
```

The report will be available as an artifact and in the workflow summary (Markdown or HTML, as selected).
