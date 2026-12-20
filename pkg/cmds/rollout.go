/*
Copyright AppsCode Inc. and Contributors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package cmds

import (
	"context"
	"fmt"
	"io"
	"text/tabwriter"

	api "kubeops.dev/cattleset/apis/apps/v1"
	"kubeops.dev/cattleset/pkg/controller/cattleset"

	"github.com/spf13/cobra"
	apps "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// RolloutFieldManager is the field manager of a rollback's spec edit.
const RolloutFieldManager = "cattleset-rollout"

type kubeFlags struct {
	kubeconfig string
	context    string
	namespace  string
}

func (f *kubeFlags) add(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.kubeconfig, "kubeconfig", "", "Path to the kubeconfig file (default: KUBECONFIG or ~/.kube/config)")
	cmd.Flags().StringVar(&f.context, "context", "", "The kubeconfig context to use")
	cmd.Flags().StringVarP(&f.namespace, "namespace", "n", "", "Namespace of the CattleSet (default: the context's namespace)")
}

// client builds a client for the hub (where CattleSets live) and the namespace
// to use.
func (f *kubeFlags) client() (client.Client, string, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	rules.ExplicitPath = f.kubeconfig
	cc := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{CurrentContext: f.context})
	cfg, err := cc.ClientConfig()
	if err != nil {
		return nil, "", err
	}
	ns := f.namespace
	if ns == "" {
		if ns, _, err = cc.Namespace(); err != nil {
			return nil, "", err
		}
	}
	scheme := runtime.NewScheme()
	if err := api.AddToScheme(scheme); err != nil {
		return nil, "", err
	}
	if err := apps.AddToScheme(scheme); err != nil {
		return nil, "", err
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	return c, ns, err
}

// NewCmdRollout is `cattleset rollout`. Installed as kubectl-cattleset it is also
// `kubectl cattleset rollout ...`.
func NewCmdRollout(ctx context.Context) *cobra.Command {
	cmd := &cobra.Command{
		Use:               "rollout",
		Short:             "Show or roll back a CattleSet's rollout history",
		DisableAutoGenTag: true,
		// Cobra runs only the nearest PersistentPreRun: this keeps the operator's
		// flag dump (set on the root command) out of a user-facing CLI.
		PersistentPreRun: func(*cobra.Command, []string) {},
	}

	var hf kubeFlags
	history := &cobra.Command{
		Use:               "history NAME",
		Short:             "List the recorded pod-template revisions of a CattleSet",
		Args:              cobra.ExactArgs(1),
		DisableAutoGenTag: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, ns, err := hf.client()
			if err != nil {
				return err
			}
			return RolloutHistory(ctx, c, ns, args[0], cmd.OutOrStdout())
		},
	}
	hf.add(history)

	var uf kubeFlags
	var toRevision int64
	undo := &cobra.Command{
		Use:   "undo NAME",
		Short: "Roll a CattleSet back to an earlier pod template",
		Long: "Replace spec.template with a recorded revision (the previous one by default). The change rolls out site by\n" +
			"site like any other template change. With GitOps, change the template in Git instead: the tool would\n" +
			"otherwise revert the rollback.",
		Args:              cobra.ExactArgs(1),
		DisableAutoGenTag: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, ns, err := uf.client()
			if err != nil {
				return err
			}
			return RolloutUndo(ctx, c, ns, args[0], toRevision, cmd.OutOrStdout())
		},
	}
	uf.add(undo)
	undo.Flags().Int64Var(&toRevision, "to-revision", 0, "The revision to roll back to. 0 means the previous revision.")

	cmd.AddCommand(history, undo)
	return cmd
}

// RolloutHistory prints the revisions recorded for a CattleSet, oldest first,
// marking the one the spec carries now.
func RolloutHistory(ctx context.Context, c client.Client, ns, name string, out io.Writer) error {
	cs := &api.CattleSet{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, cs); err != nil {
		return err
	}
	revs, err := cattleset.OwnedRevisions(ctx, c, cs)
	if err != nil {
		return err
	}
	cur := cattleset.RevisionName(cs.Name, cs.Spec.Template)
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "REVISION\tCURRENT\tTEMPLATE-HASH\tCHANGE-CAUSE")
	for _, cr := range revs {
		mark := ""
		if cr.Name == cur {
			mark = "*"
		}
		cause := cr.Annotations[cattleset.ChangeCauseAnnotation]
		if cause == "" {
			cause = "<none>"
		}
		_, _ = fmt.Fprintf(w, "%d\t%s\t%s\t%s\n", cr.Revision, mark, cr.Labels[api.RevisionLabel], cause)
	}
	return w.Flush()
}

// RolloutUndo replaces spec.template with a recorded revision: toRevision, or the
// newest revision other than the current one when toRevision is 0. The patch is
// optimistic-locked, so a concurrent spec edit fails it instead of being lost.
func RolloutUndo(ctx context.Context, c client.Client, ns, name string, toRevision int64, out io.Writer) error {
	cs := &api.CattleSet{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, cs); err != nil {
		return err
	}
	revs, err := cattleset.OwnedRevisions(ctx, c, cs)
	if err != nil {
		return err
	}
	cur := cattleset.RevisionName(cs.Name, cs.Spec.Template)

	var target *apps.ControllerRevision
	for i := len(revs) - 1; i >= 0; i-- {
		if toRevision == 0 && revs[i].Name != cur || toRevision != 0 && revs[i].Revision == toRevision {
			target = &revs[i]
			break
		}
	}
	switch {
	case target == nil && toRevision != 0:
		return fmt.Errorf("cattleset %s/%s has no revision %d (see `rollout history`)", ns, name, toRevision)
	case target == nil:
		return fmt.Errorf("cattleset %s/%s has no earlier revision to roll back to", ns, name)
	case target.Name == cur:
		_, _ = fmt.Fprintf(out, "cattleset %s/%s is already at revision %d, nothing to do\n", ns, name, target.Revision)
		return nil
	}

	tmpl, err := cattleset.RevisionTemplate(target)
	if err != nil {
		return err
	}
	orig := cs.DeepCopy()
	cs.Spec.Template = tmpl
	// The change cause goes back with the template, as with a Deployment, so
	// the history keeps saying why each template exists.
	if cause, ok := target.Annotations[cattleset.ChangeCauseAnnotation]; ok {
		if cs.Annotations == nil {
			cs.Annotations = map[string]string{}
		}
		cs.Annotations[cattleset.ChangeCauseAnnotation] = cause
	} else {
		delete(cs.Annotations, cattleset.ChangeCauseAnnotation)
	}
	if err := c.Patch(ctx, cs, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{}), client.FieldOwner(RolloutFieldManager)); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "cattleset %s/%s rolled back to revision %d\n", ns, name, target.Revision)
	if cs.Spec.Paused {
		_, _ = fmt.Fprintln(out, "note: the CattleSet is paused; the rollback rolls out when it is resumed")
	}
	return nil
}
