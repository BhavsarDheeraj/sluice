import io
import tarfile
import tempfile
import unittest
from pathlib import Path
from validate_release import validate


class ReleaseArchiveTest(unittest.TestCase):
    def check(self, names, valid, link=False):
        with tempfile.TemporaryDirectory() as directory:
            path=Path(directory)/'release.tgz'
            with tarfile.open(path,'w:gz') as archive:
                for name in names:
                    entry=tarfile.TarInfo(name)
                    entry.size=1
                    if link: entry.type=tarfile.SYMTYPE;entry.linkname='/etc/passwd';entry.size=0
                    archive.addfile(entry,io.BytesIO(b'x'))
            if valid: validate(path)
            else:
                with self.assertRaises(ValueError): validate(path)

    def test_binary(self):
        self.check(['RELEASE','sluice'],True)
        self.check(['./RELEASE','./sluice'],True)

    def test_missing(self):
        self.check(['sluice'],False)
        self.check(['RELEASE'],False)

    def test_unsafe(self):
        for name in ['../escape','/etc/passwd','other/file','sluice','RELEASE']:
            self.check(['RELEASE','sluice',name],False)
        self.check(['RELEASE','sluice'],False,link=True)

    def test_nothing_but_the_binary(self):
        # A release is the static binary and its version file; anything else is refused.
        for name in ['package.json','package-lock.json','node_modules/playwright/package.json','extra/service.mjs']:
            self.check(['RELEASE','sluice',name],False)


if __name__=='__main__': unittest.main()
