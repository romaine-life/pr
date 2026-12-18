// ix/pr's doors (kb ix-doors-declared-in-c-generated-at-build; ix/decl's decl_doors.h): what it calls outside ix
// itself. Its Forgejo calls go through ix/forgejo-api's doors and its git through ix/libgit2-world's. The build makes
// the only code that calls it (<pr_doors.h>), and ix.exe says it in its record.
#define PR_DOORS(IN, OUT, KEEPS)                                                                                   \
    OUT(openproject, "https://openproject.home.romaine.life", DECL_DOOR_BY_OPENBAO | DECL_DOOR_BOOTSTRAP,          \
        "OpenProject's API: whether the work package a PR's description links is one it has; until the work "     \
        "items are born into ix")
