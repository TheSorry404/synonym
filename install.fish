# Installs synonym for the fish shell on macOS and Linux, or updates it:
#
#   curl -fsSL https://github.com/TheSorry404/synonym/releases/latest/download/install.fish | source
#
# install.sh from the same place does the download. This sets the PATH the way fish
# needs it, no matter which shell is your default one, so that syn works right away
# in the window you are in and in all new ones.
#
# The variables described in install.sh work here, too. Use "set" to set them first.

function __synonym_install
    set -l from https://github.com/TheSorry404/synonym/releases/latest/download
    set -q SYNONYM_DOWNLOAD_URL; and set from $SYNONYM_DOWNLOAD_URL
    set -l dir ~/.local/bin
    set -q SYNONYM_INSTALL_DIR; and set dir $SYNONYM_INSTALL_DIR
    string match -q '/*' -- $dir; or set dir $PWD/$dir

    # With the folder on the PATH, install.sh does not touch any settings.
    set -l path $PATH
    contains -- $dir $path; or set path $dir $path
    curl -fsSL $from/install.sh |
        env SYNONYM_INSTALL_DIR=$dir SYNONYM_DOWNLOAD_URL=$from PATH=(string join : $path) sh
    test "$pipestatus" = "0 0"; or return 1

    if not contains -- $dir $PATH
        set -gx PATH $dir $PATH
        set -l file $__fish_config_dir/conf.d/synonym.fish
        set -l name (string escape -- $dir)
        mkdir -p $__fish_config_dir/conf.d
        and echo "contains -- $name \$PATH; or set -gx PATH $name \$PATH" >$file
        and echo "Added $dir to your PATH in $file. syn works in this window and in all new ones."
    end
end
__synonym_install
functions -e __synonym_install
