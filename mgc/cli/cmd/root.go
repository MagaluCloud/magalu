package cmd

import (
	"fmt"
	"os"
	"regexp"
	"runtime"
	"slices"

	"github.com/MagaluCloud/magalu/mgc/cli/ui/progress_bar"
	mgcLoggerPkg "github.com/MagaluCloud/magalu/mgc/core/logger"
	mgcSdk "github.com/MagaluCloud/magalu/mgc/sdk"
	"github.com/MagaluCloud/magalu/mgc/sdk/preview"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stoewer/go-strcase"
)

const (
	loggerConfigKey = "logging"
	defaultRegion   = "br-se1"
	apiKeyEnvVar    = "MGC_API_KEY"
)

var argParser = &osArgParser{}

var pb *progress_bar.ProgressBar

func normalizeFlagName(f *pflag.FlagSet, name string) pflag.NormalizedName {
	name = strcase.KebabCase(name)
	return pflag.NormalizedName(name)
}

func Execute(version string) (err error) {
	sdk := &mgcSdk.Sdk{}
	sdk.SetVersion(version)

	vv := fmt.Sprintf("%s (%s/%s)",
		version,
		runtime.GOOS,
		runtime.GOARCH)

	rootCmd := &cobra.Command{
		Use:     "mgc",
		Version: vv,
		Short:   "Magalu Cloud CLI",
		Long: `
	███╗   ███╗ ██████╗  ██████╗     ██████╗██╗     ██╗
	████╗ ████║██╔════╝ ██╔════╝    ██╔════╝██║     ██║
	██╔████╔██║██║  ███╗██║         ██║     ██║     ██║
	██║╚██╔╝██║██║   ██║██║         ██║     ██║     ██║
	██║ ╚═╝ ██║╚██████╔╝╚██████╗    ╚██████╗███████╗██║
	╚═╝     ╚═╝ ╚═════╝  ╚═════╝     ╚═════╝╚══════╝╚═╝

Magalu Cloud CLI is a command-line interface for the Magalu Cloud.
It allows you to interact with the Magalu Cloud to manage your resources.
`,
		SilenceErrors: true, // ####    Hack: true to avoid panic on error / false to debug error
		SilenceUsage:  true, // ####
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	rootCmd.SetGlobalNormalizationFunc(normalizeFlagName)

	rootCmd.SetHelpCommandGroupID("other")
	rootCmd.SetCompletionCommandGroupID("other")
	configureOutputColor(rootCmd)
	addOutputFlag(rootCmd)
	addLogFilterFlag(rootCmd, getLogFilterConfig(sdk))
	addLogDebugFlag(rootCmd)
	addTimeoutFlag(rootCmd)
	addWaitTerminationFlag(rootCmd)
	addRetryUntilFlag(rootCmd)
	addPaginateFlag(rootCmd)
	addBypassConfirmationFlag(rootCmd)
	addShowInternalFlag(rootCmd)
	addShowHiddenFlag(rootCmd)
	addRawOutputFlag(rootCmd)
	addApiKeyFlag(rootCmd)

	rootCmd.InitDefaultHelpFlag()

	if hasOutputFormatHelp(rootCmd) {
		return nil
	}

	if err = initLogger(sdk, getLogFilterFlag(rootCmd)); err != nil {
		return err
	}

	rootCmd.AddCommand(newDumpTreeCmd(sdk))

	mainArgs := argParser.MainArgs()

	loadErr := loadSdkCommandTree(sdk, rootCmd, mainArgs)
	if loadErr != nil {
		logger().Debugw("failed to load command tree", "error", loadErr)
	}
	addGroups(rootCmd, sdk)

	defer func() {
		_ = mgcLoggerPkg.Root().Sync()
	}()

	rootCmd.SetArgs(mainArgs)
	err = rootCmd.Execute()
	if err == nil && loadErr != nil {
		err = loadErr
	}
	// looking for flags like raw, debug, api-key, etc... ? see: mgc/cli/cmd/handle_executor.go - tip: there is a nice point to put an breakpoint
	err = showHelpForError(rootCmd, mainArgs, err) // since we SilenceUsage and SilenceErrors
	return err
}

// addGroups registers the sections of the help, which cobra checks only when it
// runs. Preview is told by the commands loaded, not by a look of its own at the
// installed modules: the two could disagree, and cobra panics on a command in
// a group never registered, and prints the title of a group with nothing in it.
func addGroups(rootCmd *cobra.Command, sdk *mgcSdk.Sdk) {
	hasPreview := slices.ContainsFunc(rootCmd.Commands(), func(cmd *cobra.Command) bool {
		return cmd.GroupID == preview.GroupID
	})

	rootCmd.AddGroup(&cobra.Group{
		ID:    "catalog",
		Title: "Products:",
	})
	if hasPreview {
		rootCmd.AddGroup(&cobra.Group{
			ID:    preview.GroupID,
			Title: "Preview:",
		})
	}
	rootCmd.AddGroup(&cobra.Group{
		ID:    "settings",
		Title: "Settings:",
	})
	rootCmd.AddGroup(&cobra.Group{
		ID:    "other",
		Title: "Other commands:",
	})
	// After the colors, which rewrite the same template.
	if hasPreview {
		installPreviewMarks(rootCmd, sdk.Group)
	}
}

func setKeyPair(sdk *mgcSdk.Sdk) {
	objId := os.Getenv("MGC_OBJ_KEY_ID")
	objKey := os.Getenv("MGC_OBJ_KEY_SECRET")

	if objId != "" && objKey != "" {
		sdk.Config().AddTempKeyPair("apikey",
			objId,
			objKey,
		)
	}
}

func setApiKey(rootCmd *cobra.Command, sdk *mgcSdk.Sdk) {
	if key := getApiKeyFlag(rootCmd); key != "" {
		_ = sdk.Auth().SetAPIKey(key)
		return
	}

	if key := os.Getenv(apiKeyEnvVar); key != "" {
		_ = sdk.Auth().SetAPIKey(key)
		return
	}
}

func getLastFlag(s string) string {
	re := regexp.MustCompile(`-(\w)`)
	matches := re.FindAllStringSubmatch(s, -1)
	if len(matches) > 0 {
		lastMatch := matches[len(matches)-1]
		if len(lastMatch) > 1 {
			return lastMatch[0]
		}
	}
	return ""
}

func setDefaultRegion(sdk *mgcSdk.Sdk) {
	var region string
	err := sdk.Config().Get("region", &region)
	if err != nil {
		logger().Debugw("failed to get region from config", "error", err)
		return
	}
	if region == "" {
		region = defaultRegion
		err = sdk.Config().Set("region", region)
		if err != nil {
			logger().Debugw("failed to set region in config", "error", err)
			return
		}
	}
}
