Contents of the git repository the e2e fake GitHub serves as e2e/fixtures.
Argo CD syncs the apps in e2e/manifests/applications.yaml from it; the tests
open pull requests against it.
