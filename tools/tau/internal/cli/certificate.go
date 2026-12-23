package cli

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

const certificateKind = "certificate"

// certificateCommand uploads a provided certificate's chain and key: the one way a
// key reaches the cloud, never through git.
func certificateCommand(env Env) *cobra.Command {
	var chainFile, keyFile string
	upload := &cobra.Command{
		Use:   "upload <certificate>",
		Short: "upload a provided certificate's chain and key, which the cloud serves its names with",
		Long: "Upload a certificate the project declares with source: provided. Its leaf must cover every name it\n" +
			"declares in each environment deployed, and its key must be the leaf's. Deploy the declaration first.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := arg(args, 0)
			if name == "" {
				return errors.New("a certificate is required: its name, or scope/name")
			}
			if chainFile == "" || keyFile == "" {
				return errors.New("--chain and --key are required: the PEM files of the chain, leaf first, and of its private key")
			}
			p, err := configuration(cmd, certificateKind)
			if err != nil {
				return err
			}
			certificate, err := p.IDOf(certificateKind, name)
			if err != nil {
				return err
			}
			id, err := projectID(cmd)
			if err != nil {
				return err
			}
			chain, err := os.ReadFile(chainFile)
			if err != nil {
				return err
			}
			key, err := os.ReadFile(keyFile)
			if err != nil {
				return err
			}
			defer clear(key)
			cl, err := client(cmd, env)
			if err != nil {
				return err
			}
			c, err := cl.UploadCertificate(cmd.Context(), id, certificate, chain, key)
			if err != nil {
				return err
			}
			t := theme(env)
			text := fmt.Sprintf("%s\n  covers %s\n  expires %s\n", t.Title.Render(name+" is uploaded"),
				t.Accent.Render(strings.Join(c.Names, ", ")), c.NotAfter.Format(time.RFC3339))
			return emit(cmd, env, c, text)
		},
	}
	upload.Flags().StringVar(&chainFile, "chain", "", "the certificate's chain, PEM, leaf first")
	upload.Flags().StringVar(&keyFile, "key", "", "the leaf's private key, PEM")
	addDir(upload)
	addProject(upload)

	root := &cobra.Command{
		Use:   "certificate",
		Short: "upload a certificate the project provides itself",
	}
	root.AddCommand(upload)
	return root
}
