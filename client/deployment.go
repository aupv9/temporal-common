package client

import (
	"context"
	"errors"
	"fmt"

	"go.temporal.io/sdk/client"
)

// SetCurrentDeploymentVersion makes buildID the current version of the
// worker deployment, so the server sends new workflows (and, for
// auto-upgrade workflows, the next tasks of running ones) to that build's
// workers.
//
// Call it once per rollout from the deploy pipeline, after the new build's
// workers are running — not from every replica at startup, which would let
// each new pod promote itself before the rollout is healthy. The server
// rejects a build whose workers have not polled yet; retry until they have.
// `temporal worker deployment set-current-version` does the same from a shell.
func SetCurrentDeploymentVersion(ctx context.Context, c client.Client, deploymentName, buildID string) error {
	if deploymentName == "" || buildID == "" {
		return errors.New("temporal-common: SetCurrentDeploymentVersion needs a deployment name and a build ID")
	}
	_, err := c.WorkerDeploymentClient().GetHandle(deploymentName).SetCurrentVersion(ctx,
		client.WorkerDeploymentSetCurrentVersionOptions{BuildID: buildID})
	if err != nil {
		return fmt.Errorf("set current version of deployment %q to build %q: %w", deploymentName, buildID, err)
	}
	return nil
}

// SetCurrentDeploymentVersion makes this Engine's Config.Versioning build the
// current version of its deployment. See the package-level
// SetCurrentDeploymentVersion for when to call it.
func (e *Engine) SetCurrentDeploymentVersion(ctx context.Context) error {
	v := e.config.Versioning
	if !v.enabled() {
		return errors.New("temporal-common: Config.Versioning is not set")
	}
	return SetCurrentDeploymentVersion(ctx, e.client, v.DeploymentName, v.BuildID)
}
