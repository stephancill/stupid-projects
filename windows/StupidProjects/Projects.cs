using System.Runtime.InteropServices;
using System.Text;
using System.Text.Json;
using System.Text.RegularExpressions;

namespace StupidProjects;

public sealed record Project(string Path, string? Name, DateTimeOffset? LastOpenedAt)
{
    public string DisplayName => !string.IsNullOrEmpty(Name) ? Name : System.IO.Path.GetFileName(Path.TrimEnd('\\', '/')) is { Length: > 0 } last ? last : Path;
}

/// Discovers recent OpenCode and Claude Code projects, like the macOS app's `loadAllRecentProjects`.
public static partial class Projects
{
    static readonly string Home = Environment.GetFolderPath(Environment.SpecialFolder.UserProfile);

    /// New projects created from the web app go here.
    public static readonly string NewProjectsRoot = System.IO.Path.Combine(Home, "environments", "personal");

    public const string ProjectNameRule = "Project names may only contain letters, digits, '.', '_' and '-', and must start with a letter or digit";

    [GeneratedRegex("^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$")]
    private static partial Regex ProjectNamePattern();

    public static bool IsValidProjectName(string name) => ProjectNamePattern().IsMatch(name);

    public static List<Project> LoadAll(int? limit)
    {
        var byPath = new Dictionary<string, Project>(StringComparer.OrdinalIgnoreCase);
        foreach (var project in LoadOpenCode().Concat(LoadClaude()))
        {
            if (!byPath.TryGetValue(project.Path, out var existing))
            {
                byPath[project.Path] = project;
                continue;
            }
            var latest = Max(existing.LastOpenedAt, project.LastOpenedAt);
            byPath[project.Path] = existing with { Name = existing.Name ?? project.Name, LastOpenedAt = latest };
        }
        return byPath.Values
            .OrderByDescending(project => project.LastOpenedAt ?? DateTimeOffset.MinValue)
            .Take(limit ?? int.MaxValue)
            .ToList();
    }

    static DateTimeOffset? Max(DateTimeOffset? a, DateTimeOffset? b) => a is null ? b : b is null ? a : a > b ? a : b;

    /// A folder directly inside `NewProjectsRoot`: a project created from the web app is not listed until
    /// Claude Code writes its first transcript.
    public static bool IsNewProjectFolder(string path)
    {
        var full = System.IO.Path.GetFullPath(path).TrimEnd('\\');
        var parent = System.IO.Path.GetDirectoryName(full);
        return parent != null
            && string.Equals(parent, System.IO.Path.GetFullPath(NewProjectsRoot).TrimEnd('\\'), StringComparison.OrdinalIgnoreCase)
            && Directory.Exists(full);
    }

    /// Claude Code stores transcripts in `~/.claude/projects/<encoded-cwd>/<session>.jsonl`, where the encoded
    /// name replaces every non-alphanumeric character of the cwd with `-` (`C:\Users\me` becomes
    /// `C--Users-me`). The encoding is lossy, so the real path comes from a `cwd` field that encodes to the
    /// folder name.
    static IEnumerable<Project> LoadClaude()
    {
        var root = System.IO.Path.Combine(Home, ".claude", "projects");
        if (!Directory.Exists(root)) yield break;
        foreach (var directory in Directory.EnumerateDirectories(root))
        {
            var transcripts = new DirectoryInfo(directory).EnumerateFiles("*.jsonl")
                .OrderByDescending(file => file.LastWriteTimeUtc)
                .ToList();
            if (transcripts.Count == 0) continue;
            var encodedName = System.IO.Path.GetFileName(directory);
            var path = transcripts.Select(file => ClaudeWorkingDirectory(file.FullName, encodedName)).FirstOrDefault(cwd => cwd != null);
            if (path == null)
            {
                Log.Event($"claude project skipped: no matching cwd for {encodedName}");
                continue;
            }
            yield return new Project(path, null, new DateTimeOffset(transcripts[0].LastWriteTimeUtc));
        }
    }

    static string? ClaudeWorkingDirectory(string transcriptPath, string encodedName)
    {
        try
        {
            using var stream = new FileStream(transcriptPath, FileMode.Open, FileAccess.Read, FileShare.ReadWrite | FileShare.Delete);
            var buffer = new byte[256 * 1024];
            var count = stream.ReadAtLeast(buffer, buffer.Length, throwOnEndOfStream: false);
            foreach (var line in Encoding.UTF8.GetString(buffer, 0, count).Split('\n'))
            {
                if (!line.Contains("\"cwd\"")) continue;
                try
                {
                    using var document = JsonDocument.Parse(line);
                    if (document.RootElement.ValueKind == JsonValueKind.Object
                        && document.RootElement.TryGetProperty("cwd", out var cwd)
                        && cwd.GetString() is { } value
                        && System.IO.Path.IsPathFullyQualified(value)
                        && Encode(value) == encodedName)
                    {
                        return value;
                    }
                }
                catch (JsonException)
                {
                    // A line cut off at the read limit.
                }
            }
        }
        catch (IOException)
        {
        }
        return null;
    }

    static string Encode(string path) => new(path.Select(c => char.IsAsciiLetterOrDigit(c) ? c : '-').ToArray());

    /// OpenCode's `session_v2` table, grouped by directory, read with the SQLite that ships with Windows
    /// (`winsqlite3.dll`) so there is no dependency.
    static List<Project> LoadOpenCode()
    {
        var databasePath = System.IO.Path.Combine(Home, ".local", "share", "opencode", "opencode.db");
        var projects = new List<Project>();
        if (!File.Exists(databasePath)) return projects;
        const string query = """
            SELECT s.directory, p.name, s.time_updated
            FROM (
              SELECT directory, time_updated,
                ROW_NUMBER() OVER (PARTITION BY directory ORDER BY time_updated DESC) AS row_number
              FROM session_v2
              WHERE directory IS NOT NULL AND directory != ''
            ) s
            LEFT JOIN project p ON p.id = (
              SELECT project_id FROM session_v2 WHERE directory = s.directory ORDER BY time_updated DESC LIMIT 1
            )
            WHERE s.row_number = 1
            ORDER BY s.time_updated DESC
            """;
        // Read-only, and immutable is not set, so a concurrent OpenCode write is respected.
        if (Sqlite.sqlite3_open_v2(databasePath, out var db, Sqlite.OpenReadOnly, IntPtr.Zero) != Sqlite.Ok)
        {
            Log.Event($"opencode db open failed path={databasePath}");
            Sqlite.sqlite3_close(db);
            return projects;
        }
        try
        {
            if (Sqlite.sqlite3_prepare_v2(db, query, -1, out var statement, IntPtr.Zero) != Sqlite.Ok)
            {
                Log.Event($"opencode query failed error={Marshal.PtrToStringUTF8(Sqlite.sqlite3_errmsg(db))}");
                return projects;
            }
            try
            {
                while (Sqlite.sqlite3_step(statement) == Sqlite.Row)
                {
                    var path = Marshal.PtrToStringUTF8(Sqlite.sqlite3_column_text(statement, 0))?.Trim();
                    if (string.IsNullOrEmpty(path) || !System.IO.Path.IsPathFullyQualified(path)) continue;
                    // OpenCode stores `C:/...`; Claude Code and Windows use `C:\...`.
                    path = System.IO.Path.TrimEndingDirectorySeparator(System.IO.Path.GetFullPath(path));
                    var name = Marshal.PtrToStringUTF8(Sqlite.sqlite3_column_text(statement, 1))?.Trim();
                    DateTimeOffset? updated = Sqlite.sqlite3_column_type(statement, 2) == Sqlite.Null
                        ? null
                        : DateTimeOffset.FromUnixTimeMilliseconds(Sqlite.sqlite3_column_int64(statement, 2));
                    projects.Add(new Project(path, string.IsNullOrEmpty(name) ? null : name, updated));
                }
            }
            finally
            {
                Sqlite.sqlite3_finalize(statement);
            }
        }
        finally
        {
            Sqlite.sqlite3_close(db);
        }
        return projects;
    }

    static partial class Sqlite
    {
        public const int Ok = 0;
        public const int Row = 100;
        public const int Null = 5;
        public const int OpenReadOnly = 0x00000001;

        [LibraryImport("winsqlite3.dll", StringMarshalling = StringMarshalling.Utf8)]
        public static partial int sqlite3_open_v2(string filename, out IntPtr db, int flags, IntPtr vfs);

        [LibraryImport("winsqlite3.dll")]
        public static partial int sqlite3_close(IntPtr db);

        [LibraryImport("winsqlite3.dll", StringMarshalling = StringMarshalling.Utf8)]
        public static partial int sqlite3_prepare_v2(IntPtr db, string sql, int length, out IntPtr statement, IntPtr tail);

        [LibraryImport("winsqlite3.dll")]
        public static partial int sqlite3_step(IntPtr statement);

        [LibraryImport("winsqlite3.dll")]
        public static partial int sqlite3_finalize(IntPtr statement);

        [LibraryImport("winsqlite3.dll")]
        public static partial IntPtr sqlite3_column_text(IntPtr statement, int column);

        [LibraryImport("winsqlite3.dll")]
        public static partial long sqlite3_column_int64(IntPtr statement, int column);

        [LibraryImport("winsqlite3.dll")]
        public static partial int sqlite3_column_type(IntPtr statement, int column);

        [LibraryImport("winsqlite3.dll")]
        public static partial IntPtr sqlite3_errmsg(IntPtr db);
    }
}
